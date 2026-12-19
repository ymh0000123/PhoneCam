// PhoneCam 的 H.264 解码助手：用 Windows 自带的 Media Foundation 解码器，
// 把手机送来的 H.264 画面解成虚拟摄像头能直接使用的 24 位色图像。
#include "h264dec.h"

#include <windows.h>
#include <intrin.h>
#include <emmintrin.h>
#include <tmmintrin.h>
#include <mfapi.h>
#include <mferror.h>
#include <mfidl.h>
#include <mftransform.h>
#include <strmif.h>
#include <codecapi.h>
#include <wmcodecdsp.h>
#include <wrl/client.h>

#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <deque>
#include <mutex>
#include <new>
#include <string>
#include <vector>

#pragma comment(lib, "mfplat.lib")
#pragma comment(lib, "mfuuid.lib")
#pragma comment(lib, "mf.lib")
#pragma comment(lib, "ole32.lib")

using Microsoft::WRL::ComPtr;

// 解码器对象的内部结构。类型名就是对外声明的不透明类型 h264dec_decoder，
// 外部只拿得到它的指针，看不到里面的成员。
struct h264dec_decoder {
    ComPtr<IMFTransform> transform;
    ComPtr<IMFMediaType> outputType;
    // 解码器的输出尺寸（像素）。
    UINT32 width = 0;
    UINT32 height = 0;
    // 有的解码器要调用方提供输出样本，这时按这个大小准备。
    bool needOutputSample = false;
    DWORD outputBufferSize = 0;
    // 累计送入的数据块数、解码器累计吐出的帧数（含后来被丢掉的旧帧）。
    int64_t pushedCount = 0;
    int64_t decodedCount = 0;
    // 调试日志：只有环境变量 PHONECAM_H264DEC_LOG 给了路径才写，用来排查送入和取帧的时序。
    FILE* log = nullptr;

    struct Frame {
        int width;
        int height;
        int64_t timestampUs;
        std::vector<uint8_t> bgr;
    };
    std::deque<Frame> queue;
    // 用过的帧缓冲收在这里，下一帧接着用，免得每帧都向系统申请一大块内存。
    std::vector<std::vector<uint8_t>> bgrPool;
    // 需要调用方提供输出样本时反复用这一份，同样不用每帧重新分配。
    ComPtr<IMFSample> outputSample;
    std::wstring lastError;

    ~h264dec_decoder() {
        if (log) fclose(log);
    }
};

// 写一条调试日志；没开日志时什么都不做。
#define DEC_LOG(d, ...)                       \
    do {                                      \
        if ((d)->log) {                       \
            fwprintf((d)->log, __VA_ARGS__);  \
            fflush((d)->log);                 \
        }                                     \
    } while (0)

namespace {

// 解好但还没被取走的帧最多留这么多，超过就丢最旧的（实时画面只关心最新的）。
constexpr size_t kMaxQueuedFrames = 4;

// 送进解码器的帧率。手机端固定按 30 帧传，这里只是给解码器一个参考值。
constexpr UINT32 kFramesPerSecond = 30;

// 一次取帧最多循环多少次、其中最多允许解码器改几次输出格式。
// 正常情况一次取帧只出一两帧；加上限是怕系统解码器行为异常时把调用线程卡死。
constexpr int kMaxDrainIterations = 64;
constexpr int kMaxRenegotiations = 4;

using Decoder = h264dec_decoder;

std::wstring describe(HRESULT hr) {
    ComPtr<IErrorInfo> info;
    if (SUCCEEDED(GetErrorInfo(0, info.ReleaseAndGetAddressOf())) && info) {
        BSTR text = nullptr;
        if (SUCCEEDED(info->GetDescription(&text)) && text) {
            std::wstring s(text, SysStringLen(text));
            SysFreeString(text);
            return s;
        }
    }
    wchar_t buf[32];
    swprintf_s(buf, L"HRESULT 0x%08X", static_cast<unsigned>(hr));
    return buf;
}

// Media Foundation 只需在整个进程里启动一次。
void ensureMediaFoundation() {
    static std::once_flag once;
    std::call_once(once, []() { MFStartup(MF_VERSION, MFSTARTUP_FULL); });
}

// 调用可能来自任意线程，而系统组件要求调用线程先初始化过 COM。
// 多线程模式下重复初始化是安全的，这里不做成对的清理。
void ensureComApartment() {
    CoInitializeEx(nullptr, COINIT_MULTITHREADED);
}

void fail(Decoder* d, const wchar_t* what, HRESULT hr) {
    d->lastError = std::wstring(what) + L"（" + describe(hr) + L"）";
}

// 给导出函数兜底：助手内部抛出的任何异常（主要是内存不够）都在这里转成失败返回，
// 不让它穿过纯 C 接口跑到调用方（Go）那边去。
template <typename Body>
int guarded(Decoder* d, Body body) noexcept {
    try {
        return body();
    } catch (const std::bad_alloc&) {
        if (d) d->lastError = L"内存不够";
        return -1;
    } catch (...) {
        if (d) d->lastError = L"解码助手内部出错";
        return -1;
    }
}

// ---------- 读码流里的信息 ----------

struct NalView {
    uint8_t type;         // NAL 单元类型：7 是序列参数集，8 是图像参数集，5 是关键帧片，1 是其它片
    const uint8_t* data;  // 不含起始码
    int length;
};

// 列出一块 Annex-B 数据里的所有 NAL 单元。起始码是 00 00 01 或 00 00 00 01。
std::vector<NalView> splitNals(const uint8_t* data, int len) {
    std::vector<NalView> nals;
    const int n = len;
    int i = 0;
    while (i + 3 <= n) {
        const bool start3 = data[i] == 0 && data[i + 1] == 0 && data[i + 2] == 1;
        const bool start4 = i + 4 <= n && data[i] == 0 && data[i + 1] == 0 && data[i + 2] == 0 && data[i + 3] == 1;
        if (!start3 && !start4) {
            ++i;
            continue;
        }
        const int payload = i + (start3 ? 3 : 4);
        int j = payload;
        while (j + 3 <= n) {
            const bool next3 = data[j] == 0 && data[j + 1] == 0 && data[j + 2] == 1;
            const bool next4 = j + 4 <= n && data[j] == 0 && data[j + 1] == 0 && data[j + 2] == 0 && data[j + 3] == 1;
            if (next3 || next4) break;
            ++j;
        }
        const int end = (j + 3 <= n) ? j : n;
        if (end > payload) {
            NalView view;
            view.type = static_cast<uint8_t>(data[payload] & 0x1F);
            view.data = data + payload;
            view.length = end - payload;
            nals.push_back(view);
        }
        i = (j > i) ? j : i + 1;
    }
    return nals;
}

// 按 H.264 的写法逐位读整数：ue(v) 是无符号的指数哥伦布码，se(v) 是有符号的。
struct BitReader {
    const uint8_t* bytes;
    int bitCount;
    int pos = 0;
    bool bad = false;

    uint32_t u(int bits) {
        uint32_t value = 0;
        for (int k = 0; k < bits; ++k) {
            if (pos >= bitCount) {
                bad = true;
                return 0;
            }
            value = (value << 1) | ((bytes[pos >> 3] >> (7 - (pos & 7))) & 1u);
            ++pos;
        }
        return value;
    }
    uint32_t ue() {
        int zeros = 0;
        while (u(1) == 0) {
            if (++zeros > 31) {
                bad = true;
                return 0;
            }
        }
        return zeros ? ((1u << zeros) - 1 + u(zeros)) : 0;
    }
    int32_t se() {
        const uint32_t k = ue();
        return (k & 1) ? static_cast<int32_t>((k + 1) / 2) : -static_cast<int32_t>(k / 2);
    }
};

// 从序列参数集（SPS）里读出画面宽高。读不出来返回 false。
bool readSpsDimensions(const uint8_t* nal, int len, UINT32* outWidth, UINT32* outHeight) {
    if (len < 4) return false;
    // 去掉为避免与起始码混淆而插入的填充字节（00 00 03 -> 00 00），跳过第 1 个字节的单元头。
    std::vector<uint8_t> rbsp;
    rbsp.reserve(static_cast<size_t>(len));
    for (int i = 1; i < len; ++i) {
        if (i + 2 < len && nal[i] == 0 && nal[i + 1] == 0 && nal[i + 2] == 3) {
            rbsp.push_back(0);
            rbsp.push_back(0);
            i += 2;
        } else {
            rbsp.push_back(nal[i]);
        }
    }

    BitReader b;
    b.bytes = rbsp.data();
    b.bitCount = static_cast<int>(rbsp.size()) * 8;

    const uint32_t profile = b.u(8);
    b.u(8);  // 各种约束标志和保留位
    b.u(8);  // level_idc
    b.ue();  // seq_parameter_set_id

    // 这些档次后面多带几项色度格式、位深和缩放矩阵的信息。
    const bool extendedProfile = profile == 100 || profile == 110 || profile == 122 || profile == 244 ||
                                 profile == 44 || profile == 83 || profile == 86 || profile == 118 ||
                                 profile == 128 || profile == 138 || profile == 139 || profile == 134 ||
                                 profile == 135;
    uint32_t chromaFormat = 1;  // 0 单色，1 是 4:2:0，2 是 4:2:2，3 是 4:4:4
    uint32_t chromaArrayType = 1;  // 色度平面分开存放时按单色处理
    if (extendedProfile) {
        chromaFormat = b.ue();
        const bool separatePlanes = (chromaFormat == 3) ? (b.u(1) != 0) : false;
        chromaArrayType = separatePlanes ? 0 : chromaFormat;
        b.ue();  // 亮度位深
        b.ue();  // 色度位深
        b.u(1);  // qpprime_y_zero_transform_bypass_flag
        if (b.u(1)) {  // seq_scaling_matrix_present_flag
            const int lists = (chromaFormat != 3) ? 8 : 12;
            for (int i = 0; i < lists; ++i) {
                if (b.u(1)) {
                    const int entries = (i < 6) ? 16 : 64;
                    for (int j = 0; j < entries; ++j) b.se();
                }
            }
        }
    }

    b.ue();  // log2_max_frame_num_minus4
    const uint32_t pocType = b.ue();  // pic_order_cnt_type
    if (pocType == 0) {
        b.ue();
    } else if (pocType == 1) {
        b.u(1);
        b.se();
        b.se();
        const uint32_t cycle = b.ue();
        for (uint32_t i = 0; i < cycle && !b.bad; ++i) b.se();
    }
    b.ue();  // max_num_ref_frames
    b.u(1);  // gaps_in_frame_num_value_allowed_flag

    const uint32_t widthInMbs = b.ue() + 1;        // pic_width_in_mbs_minus1
    const uint32_t heightInMapUnits = b.ue() + 1;  // pic_height_in_map_units_minus1
    const bool frameMbsOnly = b.u(1) != 0;
    if (!frameMbsOnly) b.u(1);                     // mb_adaptive_frame_field_flag
    b.u(1);                                        // direct_8x8_inference_flag
    uint32_t cropLeft = 0, cropRight = 0, cropTop = 0, cropBottom = 0;
    if (b.u(1)) {                                  // frame_cropping_flag
        cropLeft = b.ue();
        cropRight = b.ue();
        cropTop = b.ue();
        cropBottom = b.ue();
    }
    if (b.bad) return false;

    // 一帧占 2 - frame_mbs_only_flag 个“图单元”，每个图单元 16 行。
    const uint32_t frameFactor = frameMbsOnly ? 1u : 2u;
    const uint32_t cropUnitX = (chromaArrayType == 0 || chromaArrayType == 3) ? 1u : 2u;
    const uint32_t cropUnitY = (chromaArrayType == 0) ? frameFactor : (chromaArrayType == 3 ? 1u : 2u);
    const uint32_t fullWidth = widthInMbs * 16u;
    const uint32_t fullHeight = frameFactor * heightInMapUnits * 16u;
    // 裁剪量不可能大到把画面裁没；减出来是巨大的数就说明参数集不对。
    if ((cropLeft + cropRight) * cropUnitX >= fullWidth) return false;
    if ((cropTop + cropBottom) * cropUnitY >= fullHeight) return false;
    const uint32_t width = fullWidth - (cropLeft + cropRight) * cropUnitX;
    const uint32_t height = fullHeight - (cropTop + cropBottom) * cropUnitY;
    if (width < 16 || height < 16 || width > 8192 || height > 8192) return false;

    *outWidth = width;
    *outHeight = height;
    return true;
}

// 在一块数据里找序列参数集并读出画面尺寸；找不到返回 false。
bool findDimensions(const uint8_t* data, int len, UINT32* width, UINT32* height) {
    for (const NalView& nal : splitNals(data, len)) {
        if (nal.type == 7 && readSpsDimensions(nal.data, nal.length, width, height)) return true;
    }
    return false;
}

// ---------- 解码器 ----------

// 放掉解码器并清空和它相关的一切状态，回到“还没建解码器”的样子。
void releaseDecoder(Decoder* d) {
    d->transform.Reset();
    d->outputType.Reset();
    d->queue.clear();
    d->bgrPool.clear();
    d->outputSample.Reset();
    d->width = 0;
    d->height = 0;
    d->needOutputSample = false;
    d->outputBufferSize = 0;
}

// 从解码器当前给的输出类型里选 NV12 并设上去，同时记下画面尺寸。
// 任何一步失败都把解码器放掉，让下一次送数据时重新来过。
bool negotiateOutput(Decoder* d) {
    ComPtr<IMFMediaType> chosen;
    for (DWORD i = 0;; ++i) {
        ComPtr<IMFMediaType> type;
        HRESULT hr = d->transform->GetOutputAvailableType(0, i, type.ReleaseAndGetAddressOf());
        if (hr == MF_E_NO_MORE_TYPES) break;
        if (FAILED(hr)) {
            fail(d, L"查询解码器输出格式失败", hr);
            releaseDecoder(d);
            return false;
        }
        GUID subtype = GUID_NULL;
        type->GetGUID(MF_MT_SUBTYPE, &subtype);
        if (subtype == MFVideoFormat_NV12) {
            chosen = type;
            break;
        }
    }
    if (!chosen) {
        d->lastError = L"解码器没有提供 NV12 输出格式";
        releaseDecoder(d);
        return false;
    }
    UINT32 w = 0, h = 0;
    HRESULT hr = MFGetAttributeSize(chosen.Get(), MF_MT_FRAME_SIZE, &w, &h);
    if (FAILED(hr) || w == 0 || h == 0) {
        fail(d, L"读取输出画面尺寸失败", hr);
        releaseDecoder(d);
        return false;
    }
    hr = d->transform->SetOutputType(0, chosen.Get(), 0);
    if (FAILED(hr)) {
        fail(d, L"设置解码器输出格式失败", hr);
        releaseDecoder(d);
        return false;
    }
    MFT_OUTPUT_STREAM_INFO info = {};
    hr = d->transform->GetOutputStreamInfo(0, &info);
    if (FAILED(hr)) {
        fail(d, L"查询解码器输出信息失败", hr);
        releaseDecoder(d);
        return false;
    }
    // 全部成功后才记下结果。
    d->outputType = chosen;
    d->width = w;
    d->height = h;
    d->needOutputSample = (info.dwFlags & MFT_OUTPUT_STREAM_PROVIDES_SAMPLES) == 0;
    d->outputBufferSize = info.cbSize;
    // 输出格式变了，上一次准备的输出样本可能不够大，下次取帧时按新大小重新准备。
    d->outputSample.Reset();
    return true;
}

// 打开解码器的低延迟模式。不开的话解码器会先攒一批帧再并行解码，开头要多等约一秒。
// 这个解码器要用整数类型来设（别的组件用布尔类型）；设置不上也不影响后面。
void setLowLatency(Decoder* d, IMFTransform* transform) {
    ComPtr<ICodecAPI> codecApi;
    if (SUCCEEDED(transform->QueryInterface(IID_PPV_ARGS(codecApi.ReleaseAndGetAddressOf()))) && codecApi) {
        VARIANT value = {};
        value.vt = VT_UI4;
        value.ulVal = 1;
        HRESULT hr = codecApi->SetValue(&CODECAPI_AVLowLatencyMode, &value);
        DEC_LOG(d, L"low-latency -> 0x%08X\n", static_cast<unsigned>(hr));
    }
}

// 建解码器并设置好输入输出格式。haveSize 为真时把画面尺寸等一并告诉解码器——
// 只给“主类型 + 子类型”的话，解码器会先攒一段数据自己探测，第一帧要等约一秒才出来。
bool initialize(Decoder* d, bool haveSize, UINT32 width, UINT32 height) {
    ensureComApartment();
    ensureMediaFoundation();

    ComPtr<IMFTransform> transform;
    HRESULT hr = CoCreateInstance(CLSID_CMSH264DecoderMFT, nullptr, CLSCTX_INPROC_SERVER,
                                  IID_PPV_ARGS(transform.ReleaseAndGetAddressOf()));
    if (FAILED(hr)) {
        fail(d, L"创建系统 H.264 解码器失败", hr);
        return false;
    }

    ComPtr<IMFMediaType> input;
    hr = MFCreateMediaType(input.ReleaseAndGetAddressOf());
    if (SUCCEEDED(hr)) hr = input->SetGUID(MF_MT_MAJOR_TYPE, MFMediaType_Video);
    if (SUCCEEDED(hr)) hr = input->SetGUID(MF_MT_SUBTYPE, MFVideoFormat_H264_ES);
    if (SUCCEEDED(hr) && haveSize) {
        MFSetAttributeSize(input.Get(), MF_MT_FRAME_SIZE, width, height);
        MFSetAttributeRatio(input.Get(), MF_MT_FRAME_RATE, kFramesPerSecond, 1);
        MFSetAttributeRatio(input.Get(), MF_MT_PIXEL_ASPECT_RATIO, 1, 1);
        // 码流里的隔行信息优先，这里按系统文档的推荐值给。
        input->SetUINT32(MF_MT_INTERLACE_MODE, MFVideoInterlace_MixedInterlaceOrProgressive);
    }
    if (SUCCEEDED(hr)) hr = transform->SetInputType(0, input.Get(), 0);
    if (FAILED(hr)) {
        fail(d, L"设置解码器输入格式失败", hr);
        return false;
    }

    d->transform = transform;
    if (!negotiateOutput(d)) return false;

    setLowLatency(d, transform.Get());

    hr = transform->ProcessMessage(MFT_MESSAGE_NOTIFY_BEGIN_STREAMING, 0);
    if (FAILED(hr)) {
        fail(d, L"启动解码器失败", hr);
        releaseDecoder(d);
        return false;
    }
    return true;
}

inline uint8_t clip(int v) {
    return static_cast<uint8_t>(v < 0 ? 0 : (v > 255 ? 255 : v));
}

// 单个像素的 NV12 → BGR24 换算（标量版：尾部像素和老处理器用）。
inline void nv12PixelToBgr(uint8_t y, uint8_t u, uint8_t v, uint8_t* dst) {
    const int c = y - 16;
    const int dcol = u - 128;
    const int e = v - 128;
    dst[2] = clip((298 * c + 409 * e + 128) >> 8);
    dst[1] = clip((298 * c - 100 * dcol - 208 * e + 128) >> 8);
    dst[0] = clip((298 * c + 516 * dcol + 128) >> 8);
}

// —— 用 SSE2/SSSE3 做同样的换算：每次算 16 个像素，和标量版逐位一致 ——
// 公式里的乘法和右移都按 16/32 位整数补码来算，最后向 0～255 饱和。

// 成对系数 [c, 0, c, 0, ...]：配合 pmaddwd 把 32 位色度值（低 16 位是值、高 16 位是符号）
// 乘上一个系数——符号位乘的是 0，所以负数的符号扩展不影响结果。
inline __m128i coeffPair(short c) {
    return _mm_setr_epi16(c, 0, c, 0, c, 0, c, 0);
}

// 16 个像素算完以后，B、G、R 各自是 16 个字节；要按像素拼成 48 字节的 BGR 序列。
// 这里记下拼三段 16 字节时，每一段从 B、G、R 各取哪些字节（0x80 表示填 0）。
struct BgrShuffle {
    alignas(16) uint8_t b[3][16];
    alignas(16) uint8_t g[3][16];
    alignas(16) uint8_t r[3][16];
};

constexpr BgrShuffle makeBgrShuffle() {
    BgrShuffle m{};
    for (int k = 0; k < 3; ++k) {
        for (int j = 0; j < 16; ++j) {
            m.b[k][j] = m.g[k][j] = m.r[k][j] = 0x80;
        }
    }
    for (int i = 0; i < 16; ++i) {
        for (int ch = 0; ch < 3; ++ch) {
            const int pos = i * 3 + ch;
            const int k = pos / 16;
            const int j = pos % 16;
            if (ch == 0) {
                m.b[k][j] = static_cast<uint8_t>(i);
            } else if (ch == 1) {
                m.g[k][j] = static_cast<uint8_t>(i);
            } else {
                m.r[k][j] = static_cast<uint8_t>(i);
            }
        }
    }
    return m;
}

constexpr BgrShuffle kBgrShuffle = makeBgrShuffle();

// 处理器有没有 SSSE3（按字节重排的指令 pshufb 要用）。x64 处理器基本都有；
// 没有就走上面的标量版。
bool ssse3Supported() {
    static const bool supported = []() {
        int info[4] = {};
        __cpuid(info, 0);
        if (info[0] < 1) return false;
        __cpuid(info, 1);
        return (info[2] & (1 << 9)) != 0;
    }();
    return supported;
}

// 把一帧里反复用到的系数和重排表先装进寄存器。
struct Nv12ToBgrSimd {
    __m128i kY, kUB, kUG, kVG, kVR, round, k16, k128;
    __m128i mb[3], mg[3], mr[3];

    Nv12ToBgrSimd() {
        kY = coeffPair(298);
        kUB = coeffPair(516);
        kUG = coeffPair(-100);
        kVG = coeffPair(-208);
        kVR = coeffPair(409);
        round = _mm_set1_epi32(128);
        k16 = _mm_set1_epi16(16);
        k128 = _mm_set1_epi16(128);
        for (int k = 0; k < 3; ++k) {
            mb[k] = _mm_load_si128(reinterpret_cast<const __m128i*>(kBgrShuffle.b[k]));
            mg[k] = _mm_load_si128(reinterpret_cast<const __m128i*>(kBgrShuffle.g[k]));
            mr[k] = _mm_load_si128(reinterpret_cast<const __m128i*>(kBgrShuffle.r[k]));
        }
    }

    // yterm 是 4 个像素的 298*(Y-16)，uv32 是 [U0-128, V0-128, U1-128, V1-128]（每个像素对共用一个）。
    void calc4(__m128i yterm, __m128i uv32, __m128i& b, __m128i& g, __m128i& r) const {
        // 相邻两个像素用同一个色度：摊成 [U0,U0,U1,U1] 和 [V0,V0,V1,V1]。
        const __m128i d = _mm_shuffle_epi32(uv32, _MM_SHUFFLE(2, 2, 0, 0));
        const __m128i e = _mm_shuffle_epi32(uv32, _MM_SHUFFLE(3, 3, 1, 1));
        b = _mm_srai_epi32(_mm_add_epi32(_mm_add_epi32(yterm, _mm_madd_epi16(d, kUB)), round), 8);
        g = _mm_srai_epi32(
            _mm_add_epi32(_mm_add_epi32(_mm_add_epi32(yterm, _mm_madd_epi16(d, kUG)), _mm_madd_epi16(e, kVG)), round), 8);
        r = _mm_srai_epi32(_mm_add_epi32(_mm_add_epi32(yterm, _mm_madd_epi16(e, kVR)), round), 8);
    }

    // 转换 16 个像素：yrow 指向这 16 个像素的亮度，uvrow 指向 8 对色度 [U0,V0,...,U7,V7]，
    // 结果按 B、G、R 顺序写 48 个字节到 dst。
    void block16(const uint8_t* yrow, const uint8_t* uvrow, uint8_t* dst) const {
        const __m128i zero = _mm_setzero_si128();
        const __m128i yBytes = _mm_loadu_si128(reinterpret_cast<const __m128i*>(yrow));
        const __m128i uvBytes = _mm_loadu_si128(reinterpret_cast<const __m128i*>(uvrow));

        // 前 8 个像素。
        const __m128i y16 = _mm_sub_epi16(_mm_unpacklo_epi8(yBytes, zero), k16);
        const __m128i uv16 = _mm_sub_epi16(_mm_unpacklo_epi8(uvBytes, zero), k128);
        const __m128i sgn = _mm_srai_epi16(uv16, 15);
        __m128i b0, g0, r0, b1, g1, r1;
        calc4(_mm_madd_epi16(_mm_unpacklo_epi16(y16, zero), kY),
              _mm_unpacklo_epi16(uv16, sgn), b0, g0, r0);
        calc4(_mm_madd_epi16(_mm_unpackhi_epi16(y16, zero), kY),
              _mm_unpackhi_epi16(uv16, sgn), b1, g1, r1);
        const __m128i bLo = _mm_packs_epi32(b0, b1);
        const __m128i gLo = _mm_packs_epi32(g0, g1);
        const __m128i rLo = _mm_packs_epi32(r0, r1);

        // 后 8 个像素。
        const __m128i y16b = _mm_sub_epi16(_mm_unpackhi_epi8(yBytes, zero), k16);
        const __m128i uv16b = _mm_sub_epi16(_mm_unpackhi_epi8(uvBytes, zero), k128);
        const __m128i sgnb = _mm_srai_epi16(uv16b, 15);
        __m128i b2, g2, r2, b3, g3, r3;
        calc4(_mm_madd_epi16(_mm_unpacklo_epi16(y16b, zero), kY),
              _mm_unpacklo_epi16(uv16b, sgnb), b2, g2, r2);
        calc4(_mm_madd_epi16(_mm_unpackhi_epi16(y16b, zero), kY),
              _mm_unpackhi_epi16(uv16b, sgnb), b3, g3, r3);
        const __m128i bHi = _mm_packs_epi32(b2, b3);
        const __m128i gHi = _mm_packs_epi32(g2, g3);
        const __m128i rHi = _mm_packs_epi32(r2, r3);

        const __m128i b8 = _mm_packus_epi16(bLo, bHi);
        const __m128i g8 = _mm_packus_epi16(gLo, gHi);
        const __m128i r8 = _mm_packus_epi16(rLo, rHi);

        for (int k = 0; k < 3; ++k) {
            const __m128i out = _mm_or_si128(
                _mm_or_si128(_mm_shuffle_epi8(b8, mb[k]), _mm_shuffle_epi8(g8, mg[k])),
                _mm_shuffle_epi8(r8, mr[k]));
            _mm_storeu_si128(reinterpret_cast<__m128i*>(dst + k * 16), out);
        }
    }
};

// 把一帧 NV12 转成 BGR24。
// 解码器的输出在本机上是紧凑排布的 NV12：每行正好 w 字节亮度，色度平面紧接在
// 亮度平面之后（U、V 交错存放，行数是亮度的一半）。
// 手机编码器在参数集里标的是 BT.601 有限范围，这里就按它换算；手机换了标法这里要跟着改。
// 返回 false 表示解码器给的缓冲和之前记下的画面尺寸对不上，这一帧只好丢掉。
bool convertToBgr(Decoder* d, IMFSample* sample, int64_t timestampUs, Decoder::Frame& out) {
    const UINT32 w = d->width, h = d->height;
    if (w == 0 || h == 0 || (w % 2) != 0 || (h % 2) != 0) {
        d->lastError = L"解码器给出的画面尺寸不对";
        return false;
    }
    const size_t lumaBytes = static_cast<size_t>(w) * h;  // 亮度平面
    const size_t chromaBytes = lumaBytes / 2;             // 色度平面
    const size_t need = lumaBytes + chromaBytes;

    ComPtr<IMFMediaBuffer> buffer;
    HRESULT hr = sample->ConvertToContiguousBuffer(buffer.ReleaseAndGetAddressOf());
    if (FAILED(hr)) {
        fail(d, L"读取解码输出缓冲失败", hr);
        return false;
    }

    // 先把输出缓冲分配好再锁住解码器缓冲：分配失败抛异常时不会留下没解锁的缓冲。
    out.width = static_cast<int>(w);
    out.height = static_cast<int>(h);
    out.timestampUs = timestampUs;
    out.bgr.resize(static_cast<size_t>(w) * h * 3);

    BYTE* raw = nullptr;
    DWORD capacity = 0;
    DWORD current = 0;
    hr = buffer->Lock(&raw, &capacity, &current);
    if (FAILED(hr) || !raw) {
        fail(d, L"锁定解码输出缓冲失败", hr);
        return false;
    }
    if (static_cast<size_t>(current) < need) {
        DEC_LOG(d, L"  buffer too small: current=%lu capacity=%lu need=%zu\n",
                static_cast<unsigned long>(current), static_cast<unsigned long>(capacity), need);
        buffer->Unlock();
        d->lastError = L"解码输出的缓冲比画面小";
        return false;
    }
    // 缓冲比紧凑排布还大，说明每行被补齐过；按紧凑读会错位，所以这种情况也先拒收。
    if (static_cast<size_t>(current) != need) {
        DEC_LOG(d, L"  buffer is padded: current=%lu need=%zu\n", static_cast<unsigned long>(current), need);
        buffer->Unlock();
        d->lastError = L"解码输出的缓冲每行带补齐，这种排布还没支持";
        return false;
    }

    const uint8_t* y0 = raw;
    const uint8_t* uv0 = raw + lumaBytes;
    const size_t pitch = w;

    static const Nv12ToBgrSimd simd;
    const bool useSimd = ssse3Supported();
    for (UINT32 y = 0; y < h; ++y) {
        const uint8_t* yrow = y0 + static_cast<size_t>(y) * pitch;
        const uint8_t* uvrow = uv0 + static_cast<size_t>(y / 2) * pitch;
        uint8_t* dst = out.bgr.data() + static_cast<size_t>(y) * w * 3;
        UINT32 x = 0;
        if (useSimd) {
            for (; x + 16 <= w; x += 16) {
                simd.block16(yrow + x, uvrow + x, dst + static_cast<size_t>(x) * 3);
            }
        }
        for (; x < w; ++x) {
            nv12PixelToBgr(yrow[x], uvrow[x & ~1u], uvrow[(x & ~1u) + 1], dst + static_cast<size_t>(x) * 3);
        }
    }

    buffer->Unlock();
    return true;
}

// 把解码器当前能吐出的帧全部取出并转好，送进队列。
// 解码器暂时没有更多帧可吐时返回 true；出错或行为异常返回 false（原因记在 lastError）。
bool drain(Decoder* d) {
    int renegotiations = 0;
    for (int iteration = 0; iteration < kMaxDrainIterations; ++iteration) {
        ComPtr<IMFSample> provided;
        MFT_OUTPUT_DATA_BUFFER out = {};
        if (d->needOutputSample) {
            if (d->outputSample) {
                // 复用之前核对缓冲还在、还够大，并清掉上一次残留的属性和长度，
                // 当作一块新的空缓冲交给解码器写。
                ComPtr<IMFMediaBuffer> buffer;
                DWORD maxLength = 0;
                if (FAILED(d->outputSample->GetBufferByIndex(0, buffer.ReleaseAndGetAddressOf())) || !buffer ||
                    FAILED(buffer->GetMaxLength(&maxLength)) || maxLength < d->outputBufferSize) {
                    d->outputSample.Reset();
                } else {
                    d->outputSample->DeleteAllItems();
                    buffer->SetCurrentLength(0);
                }
            }
            if (!d->outputSample) {
                ComPtr<IMFMediaBuffer> buffer;
                HRESULT hr = MFCreateMemoryBuffer(d->outputBufferSize, buffer.ReleaseAndGetAddressOf());
                if (SUCCEEDED(hr)) hr = MFCreateSample(d->outputSample.ReleaseAndGetAddressOf());
                if (SUCCEEDED(hr)) hr = d->outputSample->AddBuffer(buffer.Get());
                if (FAILED(hr)) {
                    d->outputSample.Reset();
                    fail(d, L"准备解码输出缓冲失败", hr);
                    return false;
                }
            }
            provided = d->outputSample;
            out.pSample = provided.Get();  // 只是借给它用，解码器不会因此多持有一份引用
        }
        DWORD status = 0;
        HRESULT hr = d->transform->ProcessOutput(0, 1, &out, &status);
        DEC_LOG(d, L"  out=0x%08X\n", static_cast<unsigned>(hr));
        if (hr == MF_E_TRANSFORM_NEED_MORE_INPUT) return true;
        // 解码器要求重新协商输出格式（通常是画面尺寸确定下来或发生了变化）。
        if (hr == MF_E_TRANSFORM_STREAM_CHANGE) {
            if (++renegotiations > kMaxRenegotiations) {
                fail(d, L"解码器的输出格式反复变化", hr);
                releaseDecoder(d);
                return false;
            }
            if (!negotiateOutput(d)) return false;
            continue;
        }
        if (FAILED(hr)) {
            fail(d, L"解码器取帧失败", hr);
            releaseDecoder(d);
            return false;
        }
        // 解码器自己给的样本带着一份引用计数，这里接管并在用完后释放；
        // 如果它原样退回了调用方准备的样本，那份引用本来就是调用方的，不能再接管。
        ComPtr<IMFSample> returned;
        if (out.pSample && out.pSample != provided.Get()) returned.Attach(out.pSample);
        ComPtr<IMFCollection> events;
        events.Attach(out.pEvents);

        ComPtr<IMFSample> frameSample = returned ? returned : provided;
        if (frameSample) {
            // 系统的时间戳单位是 100 纳秒。实测解码器原样带回送入时的时间戳。
            INT64 time100ns = 0;
            hr = frameSample->GetSampleTime(&time100ns);
            Decoder::Frame frame;
            if (!d->bgrPool.empty()) {
                frame.bgr = std::move(d->bgrPool.back());
                d->bgrPool.pop_back();
            }
            if (convertToBgr(d, frameSample.Get(), SUCCEEDED(hr) ? time100ns / 10 : 0, frame)) {
                d->decodedCount++;
                DEC_LOG(d, L"  frame ts=%lld\n", static_cast<long long>(frame.timestampUs));
                d->queue.push_back(std::move(frame));
                while (d->queue.size() > kMaxQueuedFrames) {
                    if (d->bgrPool.size() < kMaxQueuedFrames) d->bgrPool.push_back(std::move(d->queue.front().bgr));
                    d->queue.pop_front();
                }
            } else {
                releaseDecoder(d);
                return false;
            }
        }
    }
    fail(d, L"解码器一次吐出的帧数超出预期", E_UNEXPECTED);
    releaseDecoder(d);
    return false;
}

// ---------- 各导出函数的实现 ----------

int push(Decoder* d, const uint8_t* data, int len, int64_t timestampUs) {
    if (!d || !data || len < 0) return -2;
    if (len == 0) return 0;
    // 上一次建解码器失败后，不再反复去试；调用方要先 reset。
    if (!d->transform && !d->lastError.empty()) return -1;

    ensureComApartment();

    // 关键帧块里带着参数集：第一次见到时据此建解码器；以后尺寸变了（比如手机横竖切换）就重建。
    UINT32 width = 0, height = 0;
    if (findDimensions(data, len, &width, &height)) {
        const bool sizeChanged = d->transform && (width != d->width || height != d->height);
        if (!d->transform || sizeChanged) {
            releaseDecoder(d);
            DEC_LOG(d, L"new stream %ux%u\n", width, height);
            if (!initialize(d, true, width, height)) return -1;
        }
    } else if (!d->transform) {
        // 没等到参数集（流从中间开始）：先按最少的输入信息建解码器，它能自己找参数集，
        // 只是第一帧会晚一些出来。
        if (!initialize(d, false, 0, 0)) return -1;
    }

    ComPtr<IMFMediaBuffer> buffer;
    HRESULT hr = MFCreateMemoryBuffer(static_cast<DWORD>(len), buffer.ReleaseAndGetAddressOf());
    BYTE* dst = nullptr;
    if (SUCCEEDED(hr)) hr = buffer->Lock(&dst, nullptr, nullptr);
    if (SUCCEEDED(hr)) {
        memcpy(dst, data, static_cast<size_t>(len));
        buffer->Unlock();
        buffer->SetCurrentLength(static_cast<DWORD>(len));
    }
    ComPtr<IMFSample> sample;
    if (SUCCEEDED(hr)) hr = MFCreateSample(sample.ReleaseAndGetAddressOf());
    if (SUCCEEDED(hr)) {
        sample->AddBuffer(buffer.Get());
        // 系统的时间戳单位是 100 纳秒。
        sample->SetSampleTime(timestampUs * 10);
        hr = d->transform->ProcessInput(0, sample.Get(), 0);
    }
    DEC_LOG(d, L"push ts=%lld len=%d in=0x%08X\n", static_cast<long long>(timestampUs), len,
            static_cast<unsigned>(hr));
    if (FAILED(hr) && hr != MF_E_NOTACCEPTING) {
        fail(d, L"送入解码器失败", hr);
        releaseDecoder(d);
        return -1;
    }

    // 先把已有的帧取走；如果刚才因为“没空位”没送进去，取完再补送一次。
    if (!drain(d)) return -1;
    if (hr == MF_E_NOTACCEPTING) {
        hr = d->transform->ProcessInput(0, sample.Get(), 0);
        if (FAILED(hr)) {
            fail(d, L"送入解码器失败", hr);
            releaseDecoder(d);
            return -1;
        }
        if (!drain(d)) return -1;
    }
    d->pushedCount++;
    return 0;
}

int flush(Decoder* d) {
    // 还没建解码器说明没有任何积压，直接算成功。
    if (!d->transform) return 0;

    ensureComApartment();
    // 告诉解码器“数据送完了”，让它把手里攒着的帧都吐出来。
    HRESULT hr = d->transform->ProcessMessage(MFT_MESSAGE_COMMAND_DRAIN, 0);
    if (FAILED(hr)) {
        fail(d, L"通知解码器排空失败", hr);
        releaseDecoder(d);
        return -1;
    }
    return drain(d) ? 0 : -1;
}

int getFrame(Decoder* d, uint8_t* out, int capacity, int* width, int* height, int64_t* timestampUs) {
    if (!out || capacity < 0) return -2;
    if (d->queue.empty()) return 0;

    Decoder::Frame& f = d->queue.front();
    if (width) *width = f.width;
    if (height) *height = f.height;
    if (timestampUs) *timestampUs = f.timestampUs;

    const size_t need = f.bgr.size();
    if (static_cast<size_t>(capacity) < need) return 2;
    memcpy(out, f.bgr.data(), need);
    // 缓冲收回池里，下一帧接着用。
    if (d->bgrPool.size() < kMaxQueuedFrames && !f.bgr.empty()) {
        d->bgrPool.push_back(std::move(f.bgr));
    }
    d->queue.pop_front();
    return 1;
}

} // namespace

extern "C" {

h264dec_decoder* h264dec_create(void) {
    ensureComApartment();
    ensureMediaFoundation();

    Decoder* d = new (std::nothrow) Decoder();
    if (!d) return nullptr;

    // 解码器要等第一块数据带到画面尺寸后再建；这里只准备好调试日志。
    wchar_t* logPath = nullptr;
    size_t logPathLength = 0;
    if (_wdupenv_s(&logPath, &logPathLength, L"PHONECAM_H264DEC_LOG") == 0) {
        if (logPath && *logPath) _wfopen_s(&d->log, logPath, L"w");
    }
    free(logPath);
    return d;
}

int h264dec_push(h264dec_decoder* dec, const uint8_t* data, int len, int64_t timestamp_us) {
    Decoder* d = static_cast<Decoder*>(dec);
    return guarded(d, [&]() { return push(d, data, len, timestamp_us); });
}

int h264dec_flush(h264dec_decoder* dec) {
    Decoder* d = static_cast<Decoder*>(dec);
    if (!d) return -2;
    return guarded(d, [&]() { return flush(d); });
}

void h264dec_reset(h264dec_decoder* dec) {
    Decoder* d = static_cast<Decoder*>(dec);
    if (!d) return;
    guarded(d, [&]() {
        releaseDecoder(d);
        d->lastError.clear();
        return 0;
    });
}

int h264dec_get_frame(h264dec_decoder* dec, uint8_t* out, int capacity,
                      int* width, int* height, int64_t* timestamp_us) {
    Decoder* d = static_cast<Decoder*>(dec);
    if (!d) return -2;
    return guarded(d, [&]() { return getFrame(d, out, capacity, width, height, timestamp_us); });
}

int h264dec_counters(h264dec_decoder* dec, int64_t* pushed, int64_t* decoded) {
    Decoder* d = static_cast<Decoder*>(dec);
    if (!d) return -2;
    if (pushed) *pushed = d->pushedCount;
    if (decoded) *decoded = d->decodedCount;
    return 0;
}

void h264dec_destroy(h264dec_decoder* dec) {
    Decoder* d = static_cast<Decoder*>(dec);
    delete d;
}

int h264dec_last_error(h264dec_decoder* dec, char* buf, int capacity) {
    Decoder* d = static_cast<Decoder*>(dec);
    if (!d) return 0;
    if (!buf || capacity <= 0) return 0;
    return guarded(d, [&]() {
        // 最坏情况一个宽字符占 3 个字节，另加结尾的 0。
        std::string utf8(d->lastError.size() * 3 + 1, '\0');
        const int written = WideCharToMultiByte(CP_UTF8, 0, d->lastError.c_str(), -1, utf8.data(),
                                                static_cast<int>(utf8.size()), nullptr, nullptr);
        if (written <= 0) return 0;
        const int bytes = written - 1;  // 不含结尾的 0
        const int n = (bytes < capacity) ? bytes : capacity - 1;
        memcpy(buf, utf8.data(), static_cast<size_t>(n));
        buf[n] = '\0';
        return n;
    });
}

} // extern "C"
