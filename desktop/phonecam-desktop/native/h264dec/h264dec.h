// PhoneCam 的 H.264 解码助手接口。
// 做成纯 C 的形式（只有整数和指针参数），是为了让 Go 不借助额外工具也能直接调用。
#pragma once

#include <stdint.h>

#if defined(_WIN32)
#define H264DEC_API __cdecl
#else
#define H264DEC_API
#endif

#ifdef __cplusplus
extern "C" {
#endif

// 对外部不透明的解码器对象。
typedef struct h264dec_decoder h264dec_decoder;

// 返回码约定（下面各函数共用）：
//   0  成功，或“暂时没有帧”
//   1  取到了一帧
//   2  调用方给的缓冲不够（此时宽高已经写好，调用方可以按新尺寸重新分配）
//  -1  失败，具体原因用 h264dec_last_error 取
//  -2  参数无效
//
// 所有函数都不会把内部的异常抛给调用方：内部出错一律返回 -1。
// 解码器对象不保证能被多个线程同时使用，请在同一个线程上操作同一个对象。

// 创建解码器对象（只有在内存不足时才返回空指针）。系统解码器本身要到第一次送数据、
// 从参数集里得知画面尺寸后才建立，所以真正的问题会在第一次送数据时以 -1 报告，
// 原因用 h264dec_last_error 取。
// 调用约定标记一律写在返回类型之后：MSVC 不接受它写在指针返回类型的前面。
h264dec_decoder* H264DEC_API h264dec_create(void);

// 送入一个已编码的画面数据块（Annex-B 格式，以 00 00 00 01 起始码开头，
// 关键帧里自带参数集）。timestamp_us 是这块画面的时间戳，单位微秒，由系统解码器
// 随解出的帧带回（实测原样不变）。
// 送入后解码器会把已经解好的帧收进内部队列（最多留几帧，多了丢最旧的）。
// 收到的关键帧里画面尺寸和之前不同（比如手机横竖切换了）时，会自动重建解码器，
// 队列里的旧帧一并丢弃。
// 返回 -1 时这一块可能已经进了解码器，不要重发；用 h264dec_last_error 看原因，
// 用 h264dec_reset 清掉之后从下一个关键帧重新开始。出错之后要一直返回 -1，
// 直到调用 h264dec_reset。
int H264DEC_API h264dec_push(h264dec_decoder* dec, const uint8_t* data, int len, int64_t timestamp_us);

// 告诉解码器“数据送完了”，让它把手里攒着的帧都吐出来（之后用 h264dec_get_frame 取）。
// 只在流正常结束时收尾用；要丢掉积压的画面请用 h264dec_reset。
int H264DEC_API h264dec_flush(h264dec_decoder* dec);

// 丢掉全部状态：解码器里攒着的帧、队列里的帧、之前的出错记录。
// 流中断、丢过帧、或者上一次送数据报了 -1 之后调用；之后要等一个带参数集的关键帧才会再出画面。
// 可以传空指针。
void H264DEC_API h264dec_reset(h264dec_decoder* dec);

// 取出下一帧。画面按 B、G、R 每像素 3 字节、从上到下逐行存放，每行不补齐，
// 正好是虚拟摄像头要的格式。out 至少要有 宽×高×3 字节。
int H264DEC_API h264dec_get_frame(h264dec_decoder* dec, uint8_t* out, int capacity,
                                  int* width, int* height, int64_t* timestamp_us);

// 读出累计计数：送入了多少个数据块、解码器吐出了多少帧。
int H264DEC_API h264dec_counters(h264dec_decoder* dec, int64_t* pushed, int64_t* decoded);

// 释放解码器。可以传空指针。
void H264DEC_API h264dec_destroy(h264dec_decoder* dec);

// 把最近一次失败的文字原因（UTF-8）写进 buf，返回写入的字节数（不含结尾的 0）。
int H264DEC_API h264dec_last_error(h264dec_decoder* dec, char* buf, int capacity);

#ifdef __cplusplus
}
#endif
