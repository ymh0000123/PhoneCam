<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { Events } from '@wailsio/runtime'
import * as Stream from '../bindings/phonecam/phone/index'
import { SendOutcome } from '../bindings/phonecam/phone/models'
import type { Quality } from '../bindings/phonecam/common/proto/models'
import {
  PhonecamDisconnected,
  PhonecamQuality,
  PhonecamReconnected,
  PhonecamReconnecting,
} from '../bindings/events/index'

// 手机网页环境里有“从摄像头轨道直接取画面帧”的接口，但 TypeScript 自带的类型定义里还没有，补一条最小的。
declare class MediaStreamTrackProcessor {
  constructor(init: { track: MediaStreamTrack })
  readable: ReadableStream<VideoFrame>
}

// 网页扫码接口同样不在 TypeScript 自带类型里，这里只补用到的部分。
declare class BarcodeDetector {
  constructor(options?: { formats?: string[] })
  detect(source: CanvasImageSource): Promise<{ rawValue: string }[]>
}

// 手机原生代码通过 JavaScript 接口暴露的少量能力（见 PhoneCamNative.java）。
type NativeBridge = {
  setScreenAwake?: (on: boolean) => void
}
const nativeBridge = (window as unknown as { phonecamNative?: NativeBridge }).phonecamNative

// 一档画面的宽高是按横持写的；手机竖持时摄像头给的画面宽高是对调的。
type Phase = 'idle' | 'connecting' | 'streaming'
// 无线连接填电脑的局域网地址；数据线连接由电脑端通过 adb 开好反向通道，手机连自己的 127.0.0.1。
type Mode = 'wifi' | 'usb'

const phase = ref<Phase>('idle')
const message = ref('')
const mode = ref<Mode>(localStorage.getItem('phonecam.mode') === 'usb' ? 'usb' : 'wifi')
const host = ref(localStorage.getItem('phonecam.host') ?? '')
const port = ref(localStorage.getItem('phonecam.port') ?? '17173')
const code = ref('')
const peer = ref('')
const facing = ref<'environment' | 'user'>('environment')
// 镜像只影响画面方向和编码出来的帧，默认关闭，并把选择记在本机。
const mirror = ref(localStorage.getItem('phonecam.mirror') === '1')
const stats = reactive({ camera: '', size: '', encodedFps: 0, encodeMs: 0, encodeQueue: 0 })

// 扫码连接：只在没推流时用，临时打开后置摄像头找电脑上的二维码。
const scanning = ref(false)
const scanMessage = ref('')
const scanVideoEl = ref<HTMLVideoElement | null>(null)
const scanCanvasEl = ref<HTMLCanvasElement | null>(null)
let scanStream: MediaStream | null = null
let scanLoopId = 0
let scanActive = false
let scanner: BarcodeDetector | null = null
let scanDetecting = false

// 画布是给用户看的预览；视频元素只当画面来源，不直接显示。
// 实测这台手机的网页环境里，摄像头视频元素在屏幕上是黑的，
// 但把它的内容画到画布上就能正常显示。
const canvasEl = ref<HTMLCanvasElement | null>(null)
const videoEl = ref<HTMLVideoElement | null>(null)
const stream = ref<MediaStream | null>(null)
let drawLoopId = 0

// 推流过程中的各种对象和计数，不需要跟着界面刷新。
let reader: ReadableStreamDefaultReader<VideoFrame> | null = null
let encoder: VideoEncoder | null = null
let encodedWidth = 0
let encodedHeight = 0
let quality: Quality | null = null
// 要不要让编码器出一张基准帧。新连接、丢过帧、电脑要求时都要。
let needKey = true
let framesSinceKey = 0
let lastEncodedTs = 0
// 每次重新开始采集就加一，旧的取画面循环看到数字变了就自己退出。
let session = 0
let statsTimer = 0
let framesOut = 0
let lastFramesOut = 0
let encodeCalls = 0
let encodeTotalMs = 0
let offEvents: (() => void)[] = []
// 断线自动重连期间先暂停编码，等接回来马上补一张基准帧。
let reconnecting = false
// 摄像头帧的时间戳用的是开机时间基准，和页面时间差一个固定值。
// 每次读到帧时记下这个差的最大值（读取延迟最小的那次），用来把帧时间戳换算成 Unix 时间。
let frameSkewMs = -Infinity

const busy = computed(() => phase.value !== 'idle')

// Vue 不能直接绑定 video 的 srcObject，流变了就手动赋一次并开始播放。
watch([stream, videoEl], () => {
  const el = videoEl.value
  if (!el) return
  el.srcObject = stream.value
  if (stream.value) el.play().catch(() => {})
})

// 推流时让手机原生代码保持屏幕常亮，免得息屏后摄像头被系统停掉；不在推流就取消。
watch(phase, (value) => {
  try {
    nativeBridge?.setScreenAwake?.(value === 'streaming')
  } catch {
    // 没有原生桥（比如在电脑浏览器里调试）时忽略。
  }
})

watch(mirror, (value) => {
  localStorage.setItem('phonecam.mirror', value ? '1' : '0')
})

// Wails 绑定把 Go 返回的错误包了一层前缀，显示给用户前去掉。
const bindingErrorPrefix = 'Binding call failed: Bound method returned an error: '

function text(e: unknown): string {
  const raw = typeof e === 'string' ? e : ((e as Error)?.message ?? String(e))
  return raw.startsWith(bindingErrorPrefix) ? raw.slice(bindingErrorPrefix.length) : raw
}

// 从浏览器自报的信息里找出手机型号，连上后告诉电脑。
function deviceName(): string {
  const m = navigator.userAgent.match(/\(Linux;\s*Android[^;]*;\s*([^;)]+?)\s*\)/)
  return m ? m[1] : 'Android 手机'
}

async function connect() {
  if (busy.value) return
  message.value = ''
  const usbMode = mode.value === 'usb'
  const targetHost = usbMode ? '127.0.0.1' : host.value.trim()
  const targetPort = usbMode ? 17173 : Number(port.value)
  if (!usbMode) {
    if (!host.value.trim()) {
      message.value = '请先填电脑上显示的地址'
      return
    }
    localStorage.setItem('phonecam.host', host.value.trim())
    localStorage.setItem('phonecam.port', String(port.value))
  }
  localStorage.setItem('phonecam.mode', mode.value)
  phase.value = 'connecting'
  try {
    const result = await Stream.StreamService.Connect(targetHost, targetPort, code.value.trim(), deviceName())
    quality = result.quality
    peer.value = result.peer
    phase.value = 'streaming'
    // 等预览元素挂到页面上再开摄像头。
    await nextTick()
    await startCapture()
  } catch (e) {
    phase.value = 'idle'
    message.value = text(e)
    Stream.StreamService.Disconnect()
  }
}

// 每一帧把视频元素的当前画面画到画布上。
function drawLoop() {
  const canvas = canvasEl.value
  const source = videoEl.value
  if (canvas && source && source.videoWidth) {
    if (canvas.width !== source.videoWidth || canvas.height !== source.videoHeight) {
      canvas.width = source.videoWidth
      canvas.height = source.videoHeight
    }
    const ctx = canvas.getContext('2d')
    if (ctx) {
      if (mirror.value) {
        ctx.save()
        ctx.translate(canvas.width, 0)
        ctx.scale(-1, 1)
        ctx.drawImage(source, 0, 0)
        ctx.restore()
      } else {
        ctx.drawImage(source, 0, 0)
      }
    }
  }
  drawLoopId = requestAnimationFrame(drawLoop)
}

// 当前画面的实际方向和尺寸。WebCodecs 的 VideoFrame 带旋转/翻转信息时直接按它来；
// 老版本 WebView 没有这些信息，就按屏幕方向和摄像头朝向推算。
type FrameOrientation = {
  width: number
  height: number
  rotation: 0 | 90 | 180 | 270
  flip: boolean
  fromMetadata: boolean
}

function normalizeRotation(degrees: number): 0 | 90 | 180 | 270 {
  const stepped = Math.round(degrees / 90) * 90
  return (((stepped % 360) + 360) % 360) as 0 | 90 | 180 | 270
}

// 设备相对竖持方向转过的角度：0/90/180/270。
function screenAngle(): number | null {
  const orientation = (screen as { orientation?: { angle?: number; type?: string } }).orientation
  if (orientation) {
    if (typeof orientation.angle === 'number' && Number.isFinite(orientation.angle)) {
      return normalizeRotation(orientation.angle)
    }
    const byType: Record<string, number> = {
      'portrait-primary': 0,
      'landscape-primary': 90,
      'portrait-secondary': 180,
      'landscape-secondary': 270,
    }
    if (orientation.type && orientation.type in byType) return byType[orientation.type]
  }
  const legacy = (window as unknown as { orientation?: number }).orientation
  if (typeof legacy === 'number' && Number.isFinite(legacy)) return normalizeRotation(legacy)
  return window.innerWidth > window.innerHeight ? 90 : 0
}

// 常见安卓后置摄像头传感器方向是 90°，前置是 270°；
// 减去设备转过的角度，就是当前要把传感器原始画面顺时针转正的角度。
function screenRotation(): 0 | 90 | 180 | 270 {
  const angle = screenAngle() ?? 0
  const sensor = facing.value === 'user' ? 270 : 90
  return normalizeRotation(sensor - angle)
}

function frameOrientation(frame: VideoFrame): FrameOrientation | null {
  const raw = frame as VideoFrame & { rotation?: number; flip?: boolean; codedWidth?: number; codedHeight?: number }
  if (typeof raw.rotation === 'number' && Number.isFinite(raw.rotation)) {
    const width = frame.displayWidth
    const height = frame.displayHeight
    if (!width || !height) return null
    return {
      width,
      height,
      rotation: normalizeRotation(raw.rotation),
      flip: raw.flip === true,
      fromMetadata: true,
    }
  }
  const rotation = screenRotation()
  const rawW = raw.codedWidth || frame.displayWidth
  const rawH = raw.codedHeight || frame.displayHeight
  if (!rawW || !rawH) return null
  return {
    width: rotation % 180 === 0 ? rawW : rawH,
    height: rotation % 180 === 0 ? rawH : rawW,
    rotation,
    flip: false,
    fromMetadata: false,
  }
}

// 把画面按当前方向画正到页面里可见的画布，再取出一帧不带旋转标记的画面给编码器。
// 编码器只编码像素本身，电脑端也拿不到旋转标记，所以必须在发出去之前把方向转进像素。
function bakeOrientation(frame: VideoFrame, o: FrameOrientation, mirrorImage: boolean, canvas: HTMLCanvasElement): VideoFrame | null {
  const ctx = canvas.getContext('2d')
  if (!ctx) return null
  if (canvas.width !== o.width || canvas.height !== o.height) {
    canvas.width = o.width
    canvas.height = o.height
  }
  const raw = frame as VideoFrame & { codedWidth?: number; codedHeight?: number }
  ctx.save()
  try {
    if (o.fromMetadata) {
      if (mirrorImage) {
        ctx.translate(o.width, 0)
        ctx.scale(-1, 1)
      }
      // 新版 Chromium 的 drawImage 会按帧自带的旋转和翻转信息画正。
      ctx.drawImage(frame, 0, 0, o.width, o.height)
    } else {
      const rawW = raw.codedWidth || frame.displayWidth
      const rawH = raw.codedHeight || frame.displayHeight
      ctx.translate(o.width / 2, o.height / 2)
      if (mirrorImage) ctx.scale(-1, 1)
      ctx.rotate((o.rotation * Math.PI) / 180)
      ctx.drawImage(frame, -rawW / 2, -rawH / 2, rawW, rawH)
    }
  } finally {
    ctx.restore()
  }
  return new VideoFrame(canvas, { timestamp: frame.timestamp, duration: frame.duration ?? undefined })
}

function newEncoder(mySession: number, width: number, height: number, q: Quality): VideoEncoder {
  const enc = new VideoEncoder({
    output: (chunk) => onChunk(mySession, chunk),
    error: (e) => {
      if (mySession === session) fail('编码器出错：' + e.message)
    },
  })
  enc.configure({
    codec: 'avc1.640028',
    width,
    height,
    framerate: q.fps,
    bitrate: q.bitrate,
    hardwareAcceleration: 'prefer-hardware',
    latencyMode: 'realtime',
    avc: { format: 'annexb' },
  })
  return enc
}

async function startCapture() {
  stopCapture()
  const q = quality
  if (!q) return
  const mine = session
  const s = await navigator.mediaDevices.getUserMedia({
    video: {
      facingMode: facing.value,
      width: { ideal: q.width },
      height: { ideal: q.height },
      frameRate: { ideal: q.fps, max: q.fps },
    },
    audio: false,
  })
  // 等授权、开摄像头的这段时间里，可能已经断开、或者被更新的一次采集顶掉了。
  // 这份流没人要了，立刻关掉，不能让它留在那儿占着摄像头。
  if (mine !== session || phase.value !== 'streaming') {
    s.getTracks().forEach((track) => track.stop())
    return
  }
  stream.value = s
  try {
    const track = s.getVideoTracks()[0]
    // 摄像头实际给的尺寸可能和档位不同（竖持时宽高对调），编码器按实际尺寸配。
    const settings = track.getSettings()
    const width = settings.width || q.width
    const height = settings.height || q.height
    const processor = new MediaStreamTrackProcessor({ track })
    reader = processor.readable.getReader()
    encoder = newEncoder(mine, width, height, q)
    encodedWidth = width
    encodedHeight = height
    stats.camera = track.label || '摄像头'
    stats.size = `${width} × ${height}`
    needKey = true
    framesSinceKey = 0
    lastEncodedTs = 0
    frameSkewMs = -Infinity
    framesOut = 0
    lastFramesOut = 0

    pump(mine)
    statsTimer = window.setInterval(reportStats, 1000)
  } catch (e) {
    // 配置编码器这一步失败时，流已经挂在 stream 上了，停掉它再往上报。
    stopCapture()
    throw e
  }
}

// 不断从摄像头轨道取画面、交给编码器。
async function pump(mySession: number) {
  const r = reader
  const q = quality
  if (!r || !q) return
  const minGap = (1e6 / q.fps) * 0.9
  try {
    for (;;) {
      const { value: frame, done } = await r.read()
      if (done || mySession !== session) {
        frame?.close()
        break
      }
      // 正在重连时先不编码，等接回来再补一张基准帧接着发，免得白白耗电。
      if (reconnecting) {
        frame.close()
        continue
      }
      const timestamp = frame.timestamp
      // 记录开机时间基准和页面时间的差，取最大的一次（读帧延迟最小，最接近真实采集时刻）。
      const skew = timestamp / 1000 - performance.now()
      if (skew > frameSkewMs) frameSkewMs = skew
      // 摄像头给的帧率可能比要的高，隔开取，保证按档位的帧率送。
      if (timestamp - lastEncodedTs < minGap) {
        frame.close()
        continue
      }
      // 转屏后画面宽高会变（比如 1280×720 换成 720×1280），编码器要按新尺寸重建并等下一张关键帧。
      const o = frameOrientation(frame)
      if (!o) {
        frame.close()
        continue
      }
      let enc = encoder
      // 编码器忙不过来就跳过这一帧。只是少送了画面，前后的参考关系没断，不用补基准帧。
      if (!enc || enc.state !== 'configured' || enc.encodeQueueSize > 4) {
        frame.close()
        continue
      }
      if (o.width !== encodedWidth || o.height !== encodedHeight) {
        try {
          enc.close()
        } catch {
          // 已经关了
        }
        try {
          enc = newEncoder(mySession, o.width, o.height, q)
        } catch (e) {
          encoder = null
          frame.close()
          throw e
        }
        encoder = enc
        encodedWidth = o.width
        encodedHeight = o.height
        needKey = true
        stats.size = `${o.width} × ${o.height}`
      }
      const key = needKey || framesSinceKey >= q.keyframeInterval
      const started = performance.now()
      // 转屏、帧自带翻转或打开镜像时，把这一帧画正到预览画布，再从画布取一帧交给编码器。
      // 这台手机上没挂到页面里的画布取不到摄像头画面，所以必须用页面里这块可见的画布。
      let input: VideoFrame = frame
      let baked: VideoFrame | null = null
      if (o.rotation !== 0 || o.flip || mirror.value) {
        const c = canvasEl.value
        if (!c) {
          frame.close()
          continue
        }
        try {
          baked = bakeOrientation(frame, o, mirror.value, c)
        } catch {
          baked = null
        }
        if (baked) {
          input = baked
        } else if (o.rotation !== 0 || o.flip) {
          // 方向不对的画面宁可不发，也不能发侧着或倒着的画面出去。
          frame.close()
          continue
        }
      }
      try {
        enc.encode(input, { keyFrame: key })
      } finally {
        baked?.close()
        frame.close()
      }
      encodeTotalMs += performance.now() - started
      encodeCalls++
      lastEncodedTs = timestamp
      needKey = false
      framesSinceKey = key ? 0 : framesSinceKey + 1
    }
  } catch (e) {
    if (mySession === session) fail('取画面出错：' + text(e))
  }
}

// 编码器每编好一块就交给 Go 发出去。mySession 不是当前这次采集的回调（切换档位、
// 切摄像头后旧编码器迟到的输出）一律丢掉，免得拿新采集的时间基准去算旧帧的时间戳。
function onChunk(mySession: number, chunk: EncodedVideoChunk) {
  if (mySession !== session) return
  const data = new Uint8Array(chunk.byteLength)
  chunk.copyTo(data)
  framesOut++
  // chunk.timestamp 还是开机时间基准；换算成 Unix 微秒再交给 Go 层，电脑端靠它算延迟。
  const timestampMicros = Number.isFinite(frameSkewMs)
    ? Math.round((performance.timeOrigin + chunk.timestamp / 1000 - frameSkewMs) * 1000)
    : chunk.timestamp
  Stream.StreamService.SendChunk(toBase64(data), chunk.type === 'key', timestampMicros, chunk.duration ?? 0)
    .then((outcome) => {
      if (mySession === session && outcome === SendOutcome.SendDropped) needKey = true
    })
    .catch((e) => {
      if (mySession === session) fail('发送出错：' + text(e))
    })
}

// Wails 把调用参数转成文本再过桥，二进制内容先编成 Base64。
function toBase64(bytes: Uint8Array): string {
  const withNative = bytes as Uint8Array & { toBase64?: () => string }
  if (typeof withNative.toBase64 === 'function') return withNative.toBase64()
  let binary = ''
  for (let i = 0; i < bytes.length; i += 0x8000) {
    binary += String.fromCharCode.apply(null, Array.from(bytes.subarray(i, i + 0x8000)))
  }
  return btoa(binary)
}

function reportStats() {
  stats.encodedFps = framesOut - lastFramesOut
  lastFramesOut = framesOut
  stats.encodeMs = encodeCalls ? +(encodeTotalMs / encodeCalls).toFixed(2) : 0
  stats.encodeQueue = encoder?.encodeQueueSize ?? 0
  encodeCalls = 0
  encodeTotalMs = 0
  Stream.StreamService.SendStats(stats.encodedFps, stats.encodeMs, stats.encodeQueue).catch(() => {})
}

function stopCapture() {
  session++
  if (statsTimer) {
    clearInterval(statsTimer)
    statsTimer = 0
  }
  try {
    reader?.cancel()
  } catch {
    // 已经停了
  }
  reader = null
  try {
    encoder?.close()
  } catch {
    // 已经关了
  }
  encoder = null
  encodedWidth = 0
  encodedHeight = 0
  stream.value?.getTracks().forEach((track) => track.stop())
  stream.value = null
  stats.encodedFps = 0
  stats.encodeQueue = 0
}

function switchCamera() {
  facing.value = facing.value === 'environment' ? 'user' : 'environment'
  startCapture().catch((e) => fail('切换摄像头失败：' + text(e)))
}

// 解析电脑上二维码里的 phonecam://pair?host=...&port=...&code=... 内容。
function parsePairingURI(raw: string): { host: string; port: number; code: string } | null {
  try {
    const u = new URL(raw.trim())
    if (u.protocol !== 'phonecam:' || u.hostname !== 'pair') return null
    const host = (u.searchParams.get('host') ?? '').trim()
    const port = Number(u.searchParams.get('port') ?? '')
    const code = (u.searchParams.get('code') ?? '').trim()
    if (!host || !code || !Number.isInteger(port) || port < 1 || port > 65535) return null
    return { host, port, code }
  } catch {
    return null
  }
}

// 打开后置摄像头扫码；识别到 PhoneCam 的二维码就填好地址和配对码并直接连。
async function startScan() {
  if (busy.value || scanning.value) return
  scanMessage.value = ''
  if (typeof BarcodeDetector === 'undefined') {
    scanMessage.value = '这台手机的网页环境不支持扫码，请手工填写电脑上的地址和配对码'
    return
  }
  try {
    scanner = new BarcodeDetector({ formats: ['qr_code'] })
  } catch (e) {
    scanMessage.value = '这台手机不支持扫码：' + text(e)
    return
  }
  scanning.value = true
  await nextTick()
  try {
    const s = await navigator.mediaDevices.getUserMedia({
      video: { facingMode: 'environment', width: { ideal: 1280 }, height: { ideal: 720 } },
      audio: false,
    })
    if (!scanning.value) {
      s.getTracks().forEach((track) => track.stop())
      return
    }
    scanStream = s
    const video = scanVideoEl.value
    if (video) {
      video.srcObject = s
      video.play().catch(() => {})
    }
    scanActive = true
    scanLoop()
  } catch (e) {
    stopScan()
    scanMessage.value = '打开摄像头扫码失败：' + text(e)
  }
}

// 把扫码用的视频画面画到页面上可见的画布，再交给识别接口。
function scanLoop() {
  if (!scanActive) return
  const canvas = scanCanvasEl.value
  const video = scanVideoEl.value
  if (canvas && video && video.videoWidth) {
    if (canvas.width !== video.videoWidth || canvas.height !== video.videoHeight) {
      canvas.width = video.videoWidth
      canvas.height = video.videoHeight
    }
    canvas.getContext('2d')?.drawImage(video, 0, 0)
    if (!scanDetecting) void detectScan(canvas)
  }
  scanLoopId = requestAnimationFrame(scanLoop)
}

async function detectScan(canvas: HTMLCanvasElement) {
  const detector = scanner
  if (!detector || !scanActive) return
  scanDetecting = true
  try {
    const hits = await detector.detect(canvas)
    if (!scanActive || !hits.length) return
    const target = parsePairingURI(hits[0].rawValue)
    if (!target) {
      scanMessage.value = '这不是 PhoneCam 的二维码，请对准电脑上显示的二维码'
      return
    }
    stopScan()
    mode.value = 'wifi'
    host.value = target.host
    port.value = String(target.port)
    code.value = target.code
    localStorage.setItem('phonecam.mode', 'wifi')
    localStorage.setItem('phonecam.host', target.host)
    localStorage.setItem('phonecam.port', String(target.port))
    void connect()
  } catch {
    // 某一帧没识别出来很正常，下一帧接着试。
  } finally {
    scanDetecting = false
  }
}

function stopScan() {
  scanActive = false
  scanning.value = false
  if (scanLoopId) {
    cancelAnimationFrame(scanLoopId)
    scanLoopId = 0
  }
  scanStream?.getTracks().forEach((track) => track.stop())
  scanStream = null
  if (scanVideoEl.value) scanVideoEl.value.srcObject = null
  scanner = null
  scanDetecting = false
}

function disconnect() {
  stopCapture()
  reconnecting = false
  phase.value = 'idle'
  Stream.StreamService.Disconnect()
}

// 出了没法继续的错：提示原因并回到填写页。
function fail(reason: string) {
  message.value = reason
  if (phase.value === 'streaming') {
    reconnecting = false
    phase.value = 'idle'
    stopCapture()
    Stream.StreamService.Disconnect()
  }
}

// 从后台或锁屏回到前台时，系统可能已经停掉了摄像头；还在推流就重新采集一次。
function onVisibilityChange() {
  if (document.visibilityState !== 'visible' || phase.value !== 'streaming') return
  startCapture().catch((e) => fail('恢复画面失败：' + text(e)))
}

onMounted(() => {
  drawLoop()
  document.addEventListener('visibilitychange', onVisibilityChange)
  offEvents = [
    Events.On('phonecam:needkeyframe', () => {
      needKey = true
    }),
    Events.On(PhonecamQuality, (event) => {
      quality = event.data
      if (phase.value === 'streaming') startCapture().catch((e) => fail('切换画质失败：' + text(e)))
    }),
    Events.On(PhonecamReconnecting, () => {
      if (phase.value !== 'streaming') return
      reconnecting = true
      message.value = '连接中断，正在重连…'
    }),
    Events.On(PhonecamReconnected, (event) => {
      reconnecting = false
      message.value = ''
      needKey = true
      const next = event.data
      if (
        next &&
        (next.width !== quality?.width ||
          next.height !== quality?.height ||
          next.fps !== quality?.fps ||
          next.bitrate !== quality?.bitrate ||
          next.keyframeInterval !== quality?.keyframeInterval)
      ) {
        quality = next
        if (phase.value === 'streaming') startCapture().catch((e) => fail('切换画质失败：' + text(e)))
      }
    }),
    Events.On(PhonecamDisconnected, (event) => {
      const wasReconnecting = reconnecting
      reconnecting = false
      stopCapture()
      phase.value = 'idle'
      const reason = String(event.data)
      // 自己出错时已经写过原因了，不要被“已断开”之类的通知覆盖掉；重连失败的原因要显示出来。
      if (!message.value || wasReconnecting) message.value = reason
    }),
  ]
})
onBeforeUnmount(() => {
  cancelAnimationFrame(drawLoopId)
  document.removeEventListener('visibilitychange', onVisibilityChange)
  stopScan()
  try {
    nativeBridge?.setScreenAwake?.(false)
  } catch {
    // 没有原生桥时忽略。
  }
  offEvents.forEach((off) => off())
  stopCapture()
})
</script>

<template>
  <main class="page">
    <template v-if="phase === 'streaming'">
      <video ref="videoEl" class="source" autoplay playsinline muted></video>
      <canvas ref="canvasEl" class="preview"></canvas>
      <section class="panel">
        <p class="status">正在把画面传到电脑</p>
        <p class="detail">
          {{ stats.size }} · 编码 {{ stats.encodedFps }} 帧/秒 · 编码耗时 {{ stats.encodeMs }} 毫秒 · 排队
          {{ stats.encodeQueue }}
        </p>
        <p class="detail">{{ facing === 'environment' ? '后置' : '前置' }}摄像头 · 已连上 {{ peer }}</p>
        <label class="toggle">
          <input v-model="mirror" type="checkbox" />
          <span>镜像画面（左右翻转）</span>
        </label>
        <p v-if="message" class="error">{{ message }}</p>
        <div class="buttons">
          <button class="btn" @click="switchCamera">切换前后摄像头</button>
          <button class="btn ghost" @click="disconnect">断开</button>
        </div>
      </section>
    </template>

    <section v-else-if="scanning" class="scan">
      <video ref="scanVideoEl" class="source" autoplay playsinline muted></video>
      <canvas ref="scanCanvasEl" class="preview"></canvas>
      <div class="panel">
        <p class="status">对准电脑上显示的二维码</p>
        <p class="detail">正在用后置摄像头扫码，扫到后自动填好并连接。</p>
        <p v-if="scanMessage" class="error">{{ scanMessage }}</p>
        <div class="buttons">
          <button class="btn ghost" @click="stopScan">取消扫码</button>
        </div>
      </div>
    </section>

    <section v-else class="form">
      <h1>PhoneCam</h1>
      <p class="hint">先在电脑上打开 PhoneCam，选好连接方式，再填上电脑显示的配对码。</p>
      <div class="modes">
        <button class="mode" :class="{ active: mode === 'wifi' }" :disabled="busy" @click="mode = 'wifi'">
          无线连接
        </button>
        <button class="mode" :class="{ active: mode === 'usb' }" :disabled="busy" @click="mode = 'usb'">
          数据线连接
        </button>
      </div>
      <button v-if="mode === 'wifi'" class="btn ghost" :disabled="busy" @click="startScan">
        扫码连接（扫电脑上的二维码）
      </button>
      <p v-if="scanMessage" class="error scan-note">{{ scanMessage }}</p>
      <p v-if="mode === 'usb'" class="hint">
        用 USB 线连上电脑并打开“USB 调试”，电脑上的 PhoneCam 会自动开好通道；电脑上显示“手机已连好”后填配对码即可。
      </p>
      <template v-if="mode === 'wifi'">
        <label class="field">
          <span>电脑地址</span>
          <input v-model="host" inputmode="decimal" placeholder="例如 192.168.1.5" :disabled="busy" />
        </label>
        <label class="field">
          <span>端口</span>
          <input v-model="port" inputmode="numeric" :disabled="busy" />
        </label>
      </template>
      <label class="field">
        <span>配对码</span>
        <input v-model="code" inputmode="numeric" maxlength="6" placeholder="6 位数字" :disabled="busy" />
      </label>
      <p v-if="message" class="error">{{ message }}</p>
      <button class="btn" :disabled="busy" @click="connect">
        {{ phase === 'connecting' ? '正在连接…' : '连接' }}
      </button>
    </section>
  </main>
</template>

<style scoped>
.page {
  position: fixed;
  inset: 0;
  display: flex;
  flex-direction: column;
  background: #000;
  color: #eee;
  font: 15px/1.5 system-ui, sans-serif;
}
/* 画面来源：占着和预览一样大的位置，但不画出来。 */
.source {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  visibility: hidden;
}
.preview {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  object-fit: contain;
}
.panel {
  position: absolute;
  left: 0;
  right: 0;
  bottom: 0;
  padding: 12px 16px calc(20px + env(safe-area-inset-bottom));
  background: rgba(0, 0, 0, 0.65);
}
.status {
  margin: 0;
  font-size: 17px;
  font-weight: 600;
}
.detail {
  margin: 6px 0 0;
  color: #bbb;
}
.buttons {
  display: flex;
  gap: 10px;
  margin-top: 12px;
}
.toggle {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-top: 10px;
  color: #ddd;
}
.toggle input {
  width: 20px;
  height: 20px;
  accent-color: #2d7ff9;
}
.btn {
  flex: 1;
  padding: 12px 16px;
  border: 0;
  border-radius: 8px;
  background: #2d7ff9;
  color: #fff;
  font: inherit;
}
.btn:active {
  background: #1c66d6;
}
.btn:disabled {
  opacity: 0.5;
}
.btn.ghost {
  background: #333;
}
.form {
  flex: 1;
  display: flex;
  flex-direction: column;
  gap: 14px;
  padding: calc(28px + env(safe-area-inset-top)) 22px 28px;
}
h1 {
  margin: 0;
  font-size: 26px;
}
.hint {
  margin: 0;
  color: #aaa;
}
.modes {
  display: flex;
  gap: 8px;
}
.mode {
  flex: 1;
  padding: 10px 12px;
  border: 1px solid #333;
  border-radius: 8px;
  background: #15161a;
  color: #bbb;
  font: inherit;
}
.mode.active {
  border-color: #2d7ff9;
  background: #1d3b66;
  color: #fff;
}
.mode:disabled {
  opacity: 0.5;
}
.field {
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.field span {
  color: #aaa;
  font-size: 13px;
}
.field input {
  padding: 12px 14px;
  border: 1px solid #444;
  border-radius: 8px;
  background: #15161a;
  color: #eee;
  font: inherit;
}
.field input:focus {
  outline: 1px solid #2d7ff9;
}
.form .btn {
  flex: none;
  margin-top: 8px;
}
.form .scan-note {
  margin: 0;
}
.error {
  margin: 10px 0 0;
  color: #ff8a80;
  white-space: pre-wrap;
}
</style>
