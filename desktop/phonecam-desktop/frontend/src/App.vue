<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { Events } from '@wailsio/runtime'
import * as Camera from '../bindings/phonecam/desktop/index'
import type { Status } from '../bindings/phonecam/desktop/models'
import { PhonecamStatus } from '../bindings/events/index'
import { State } from '../bindings/phonecam/desktop/internal/receiver/models'

const status = ref<Status | null>(null)
const message = ref('')
let offStatus: (() => void) | null = null

const receiver = computed(() => status.value?.receiver)
const connected = computed(() => receiver.value?.state === State.StateConnected)
const waiting = computed(() => receiver.value?.state === State.StateWaiting)
const listening = computed(() => connected.value || waiting.value)
// 虚拟摄像头没建起来时，这一栏直接显示原因。
const cameraUnavailable = computed(() => status.value?.virtualCam.startsWith('不可用') ?? false)
const vcamInstalled = computed(() => status.value?.virtualCamInstalled ?? false)
const vcamBusy = ref(false)

const statusTone = computed(() => {
  if (connected.value) return 'online'
  if (waiting.value) return 'waiting'
  return 'idle'
})
const statusLabel = computed(() => {
  if (status.value === null) return message.value ? '未开始监听' : '正在读取状态'
  if (connected.value) return '已连接手机'
  if (waiting.value) return '等待手机连接'
  return '未开始监听'
})

// 多网卡时挑一个地址写进二维码；地址列表变了就重新选。
const addresses = computed(() => receiver.value?.addresses ?? [])
const selectedAddress = ref('')
const qrSrc = ref('')
const qrError = ref('')
let qrSeq = 0

watch(
  addresses,
  (list) => {
    if (!list.length) {
      selectedAddress.value = ''
    } else if (!list.includes(selectedAddress.value)) {
      selectedAddress.value = list[0]
    }
  },
  { immediate: true },
)

async function refreshQR() {
  const mine = ++qrSeq
  const code = receiver.value?.code
  // 配对码或地址变了，旧二维码立刻作废，不能留在界面上让手机扫到过期的信息。
  qrSrc.value = ''
  qrError.value = ''
  if (!waiting.value || !code) return
  try {
    // 没选地址时把空字符串交给后端，由它给出“没有找到可用的局域网地址”之类的原因。
    const png = await Camera.CameraService.PairingQRCode(selectedAddress.value)
    if (mine !== qrSeq) return
    qrSrc.value = 'data:image/png;base64,' + png
  } catch (e) {
    if (mine !== qrSeq) return
    qrError.value = text(e)
  }
}

// 配对码、选中的地址或等待状态一变，二维码就跟着换。
watch([waiting, selectedAddress, () => receiver.value?.code], () => {
  void refreshQR()
})

async function setQuality(width: number, height: number) {
  message.value = ''
  try {
    await Camera.CameraService.SetQuality(width, height)
  } catch (e) {
    message.value = text(e)
  }
}

// Wails 绑定把 Go 返回的错误包了一层前缀，显示给用户前去掉。
const bindingErrorPrefix = 'Binding call failed: Bound method returned an error: '

function text(e: unknown): string {
  const raw = typeof e === 'string' ? e : ((e as Error)?.message ?? String(e))
  return raw.startsWith(bindingErrorPrefix) ? raw.slice(bindingErrorPrefix.length) : raw
}

async function installVCam() {
  message.value = ''
  vcamBusy.value = true
  try {
    await Camera.CameraService.InstallVirtualCamera()
    status.value = await Camera.CameraService.Status()
  } catch (e) {
    message.value = text(e)
  } finally {
    vcamBusy.value = false
  }
}

async function uninstallVCam() {
  message.value = ''
  vcamBusy.value = true
  try {
    await Camera.CameraService.UninstallVirtualCamera()
    status.value = await Camera.CameraService.Status()
  } catch (e) {
    message.value = text(e)
  } finally {
    vcamBusy.value = false
  }
}

function mbps(bps: number): string {
  return (bps / 1e6).toFixed(2) + ' Mbps'
}

async function start() {
  message.value = ''
  try {
    status.value = await Camera.CameraService.Start()
  } catch (e) {
    message.value = text(e)
  }
}

async function stop() {
  try {
    await Camera.CameraService.Stop()
    status.value = await Camera.CameraService.Status()
  } catch (e) {
    message.value = text(e)
  }
}

onMounted(() => {
  offStatus = Events.On(PhonecamStatus, (event) => {
    status.value = event.data
  })
  start()
})
onBeforeUnmount(() => offStatus?.())
</script>

<template>
  <div class="app-shell">
    <header class="topbar">
      <div class="brand">
        <span class="brand-mark" aria-hidden="true">
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
            <rect x="2.5" y="6" width="13.5" height="12" rx="3" />
            <path d="M16 10.2 21.2 7.5v9L16 13.8z" />
            <circle cx="9.2" cy="12" r="2.6" />
          </svg>
        </span>
        <div class="brand-copy">
          <h1>PhoneCam</h1>
          <p>把手机变成电脑摄像头</p>
        </div>
      </div>
      <div class="topbar-actions">
        <span class="status-pill" :class="`is-${statusTone}`" role="status" aria-live="polite">
          <span class="status-dot" aria-hidden="true"></span>
          {{ statusLabel }}
        </span>
        <button v-if="!listening" type="button" class="btn btn-primary" @click="start">开始监听</button>
        <button v-else type="button" class="btn btn-quiet" @click="stop">停止监听</button>
      </div>
    </header>
    <p v-if="message" class="banner" role="alert">{{ message }}</p>

    <main class="workspace">
      <section class="stage-card" aria-label="画面预览">
        <div class="stage-head">
          <div class="stage-title">
            <h2>画面预览</h2>
            <p v-if="connected && receiver">{{ receiver.device || '手机' }}（{{ receiver.peer }}）</p>
            <p v-else-if="waiting && receiver">端口 {{ receiver.port }} · 等待手机连接</p>
            <p v-else-if="status">尚未开始监听</p>
            <p v-else>正在读取状态…</p>
          </div>
          <div v-if="listening && receiver" class="quality" role="group" aria-label="画质">
            <button
              type="button"
              class="seg"
              :class="{ active: receiver.quality?.width === 1280 }"
              :aria-pressed="receiver.quality?.width === 1280"
              @click="setQuality(1280, 720)"
            >
              720p
            </button>
            <button
              type="button"
              class="seg"
              :class="{ active: receiver.quality?.width === 1920 }"
              :aria-pressed="receiver.quality?.width === 1920"
              @click="setQuality(1920, 1080)"
            >
              1080p
            </button>
          </div>
        </div>

        <div class="stage">
          <img v-if="connected" :src="status?.previewUrl" alt="手机画面的预览" />
          <div v-else class="stage-empty">
            <span class="stage-empty-icon" aria-hidden="true">
              <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                <rect x="2.5" y="6" width="13.5" height="12" rx="3" />
                <path d="M16 10.2 21.2 7.5v9L16 13.8z" />
                <circle cx="9.2" cy="12" r="2.6" />
              </svg>
            </span>
            <template v-if="status === null">
              <p class="empty-title">{{ message ? '没能开始监听' : '正在读取状态…' }}</p>
              <p v-if="message" class="empty-hint">
                处理上方的错误提示后，可以重新点“开始监听”。
              </p>
            </template>
            <template v-else-if="waiting">
              <p class="empty-title">等待手机连接</p>
              <p class="empty-hint">用手机扫描右侧二维码，或手动填写地址、端口和配对码。</p>
            </template>
            <template v-else>
              <p class="empty-title">还没有在监听</p>
              <p class="empty-hint">点“开始监听”，然后在手机上打开 PhoneCam 连接过来。</p>
            </template>
          </div>
        </div>

        <p v-if="listening && receiver" class="stage-foot">
          <template v-if="connected">切换画质后，会议软件需要重新选择一次 PhoneCam</template>
          <template v-else>720p 约 3 Mbps，1080p 约 6 Mbps（实际 1920×1072）</template>
        </p>
      </section>

      <aside class="side">
        <section v-if="waiting && receiver" class="panel pairing" aria-label="手机连接">
          <div class="panel-head">
            <h2>手机连接</h2>
            <span class="chip">扫码或手填</span>
          </div>
          <figure class="qr">
            <div class="qr-frame">
              <img v-if="qrSrc" :src="qrSrc" alt="手机扫码连接的二维码" />
              <p v-else-if="qrError" class="qr-note error-text">{{ qrError }}</p>
              <p v-else class="qr-note">二维码生成中…</p>
            </div>
            <figcaption>在手机上打开 PhoneCam，扫描二维码</figcaption>
          </figure>
          <label v-if="addresses.length > 1" class="field">
            <span>选择用来连接的地址</span>
            <select v-model="selectedAddress">
              <option v-for="a in addresses" :key="a" :value="a">{{ a }}</option>
            </select>
          </label>
          <dl class="facts">
            <div class="fact-wide">
              <dt>地址</dt>
              <dd class="mono">{{ selectedAddress || '（没找到局域网地址）' }}</dd>
            </div>
            <div>
              <dt>端口</dt>
              <dd class="mono">{{ receiver.port }}</dd>
            </div>
            <div>
              <dt>配对码</dt>
              <dd class="code">{{ receiver.code }}</dd>
            </div>
          </dl>
          <p class="hint">也可以在手机上把上面三项手动填进去。</p>
          <p v-if="status?.usb" class="note">{{ status.usb }}</p>
        </section>

        <section v-else-if="connected && receiver" class="panel" aria-label="实时数据">
          <div class="panel-head">
            <h2>实时数据</h2>
            <span class="chip chip-live">传输中</span>
          </div>
          <dl class="metrics">
            <div>
              <dt>收到</dt>
              <dd>{{ receiver.fps.toFixed(1) }} <span class="unit">块/秒</span></dd>
            </div>
            <div>
              <dt>码率</dt>
              <dd>{{ mbps(receiver.bitrate) }}</dd>
            </div>
            <div>
              <dt>延迟</dt>
              <dd v-if="receiver.latencyMs > 0">{{ Math.round(receiver.latencyMs) }} <span class="unit">毫秒</span></dd>
              <dd v-else>—</dd>
            </div>
            <div>
              <dt>共收到</dt>
              <dd>{{ receiver.receivedChunks }} <span class="unit">块</span></dd>
            </div>
            <div class="metric-wide">
              <dt>已解码</dt>
              <dd>{{ receiver.decodedFrames }} <span class="unit">帧</span></dd>
            </div>
          </dl>
        </section>

        <section v-else class="panel" aria-label="连接步骤">
          <div class="panel-head">
            <h2>连接步骤</h2>
          </div>
          <ol class="steps">
            <li>点“开始监听”，电脑会打开配对端口。</li>
            <li>在同一个 Wi-Fi 下打开手机上的 PhoneCam。</li>
            <li>扫描二维码，或手动填写地址、端口和配对码。</li>
          </ol>
        </section>

        <section v-if="status" class="panel" aria-label="虚拟摄像头">
          <div class="panel-head">
            <h2>虚拟摄像头</h2>
            <span
              v-if="vcamInstalled"
              class="chip"
              :class="cameraUnavailable ? 'chip-danger' : 'chip-ok'"
            >
              {{ cameraUnavailable ? '不可用' : '已安装' }}
            </span>
            <span v-else class="chip">未安装</span>
          </div>
          <template v-if="!vcamInstalled">
            <p class="hint">安装后，会议软件和浏览器就能把 PhoneCam 选作摄像头。</p>
            <div class="vcam-row">
              <button type="button" class="btn btn-secondary" :disabled="vcamBusy" @click="installVCam">
                {{ vcamBusy ? '等待管理员授权…' : '安装虚拟摄像头' }}
              </button>
              <span class="tip">首次安装需要一次管理员权限</span>
            </div>
          </template>
          <template v-else>
            <p class="vcam-state" :class="{ 'error-text': cameraUnavailable }">
              虚拟摄像头 PhoneCam：{{ status?.virtualCam }}
              <template v-if="!cameraUnavailable">
                · {{ status?.cameraInUse ? '有程序正在使用' : '还没有程序在用' }}
              </template>
            </p>
            <div class="vcam-row">
              <button type="button" class="btn btn-secondary" :disabled="vcamBusy" @click="uninstallVCam">
                {{ vcamBusy ? '正在卸载…' : '卸载虚拟摄像头' }}
              </button>
            </div>
          </template>
        </section>

        <p v-if="receiver?.lastError" class="panel panel-error" role="alert">{{ receiver.lastError }}</p>
      </aside>
    </main>
  </div>
</template>

<style scoped>
.app-shell {
  --surface: #121923;
  --surface-raised: #18212d;
  --surface-inset: #0d131b;
  --border: rgba(151, 170, 196, 0.16);
  --border-strong: rgba(151, 170, 196, 0.28);
  --text: #e9eff7;
  --text-soft: #c3cede;
  --muted: #8b9bb0;
  --accent: #5b9dff;
  --accent-soft: rgba(91, 157, 255, 0.14);
  --ok: #45d6a0;
  --warn: #f3b75a;
  --danger: #ff8585;
  --radius: 16px;
  --wails-draggable: no-drag;
  min-height: 100vh;
  display: flex;
  flex-direction: column;
  gap: 16px;
  max-width: 1440px;
  margin: 0 auto;
  padding: 20px clamp(16px, 3vw, 32px) 28px;
  color: var(--text);
  font: 14px/1.55 system-ui, -apple-system, 'Segoe UI', 'Microsoft YaHei', sans-serif;
}
.topbar {
  --wails-draggable: drag;
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 12px 24px;
  -webkit-user-select: none;
  user-select: none;
}
.brand {
  display: flex;
  align-items: center;
  gap: 12px;
  min-width: 0;
}
.brand-mark {
  flex: none;
  width: 38px;
  height: 38px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  border-radius: 12px;
  background: linear-gradient(135deg, #2c6ae0, #58a6ff);
  color: #fff;
  box-shadow: 0 6px 18px rgba(50, 120, 240, 0.28);
}
.brand-mark svg {
  width: 22px;
  height: 22px;
}
.brand-copy {
  min-width: 0;
}
.brand h1 {
  margin: 0;
  font-size: 18px;
  font-weight: 700;
  line-height: 1.2;
  letter-spacing: 0.01em;
}
.brand-copy p {
  margin: 2px 0 0;
  color: var(--muted);
  font-size: 12px;
}
.topbar-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
}
.status-pill {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  padding: 6px 12px;
  border-radius: 999px;
  border: 1px solid var(--border);
  background: var(--surface);
  color: var(--text-soft);
  font-size: 12.5px;
  white-space: nowrap;
}
.status-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  background: var(--muted);
}
.status-pill.is-online {
  color: #b7f4dd;
  border-color: rgba(69, 214, 160, 0.35);
  background: rgba(69, 214, 160, 0.1);
}
.status-pill.is-online .status-dot {
  background: var(--ok);
  box-shadow: 0 0 0 3px rgba(69, 214, 160, 0.18);
}
.status-pill.is-waiting {
  color: #fbe1b3;
  border-color: rgba(243, 183, 90, 0.35);
  background: rgba(243, 183, 90, 0.1);
}
.status-pill.is-waiting .status-dot {
  background: var(--warn);
  box-shadow: 0 0 0 3px rgba(243, 183, 90, 0.16);
  animation: pulse 1.8s ease-in-out infinite;
}
@keyframes pulse {
  50% {
    opacity: 0.45;
  }
}
.btn {
  --wails-draggable: no-drag;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  min-height: 38px;
  padding: 8px 16px;
  border-radius: 10px;
  border: 1px solid transparent;
  font: inherit;
  font-size: 13.5px;
  font-weight: 600;
  color: var(--text);
  cursor: pointer;
  transition: background 0.16s ease, border-color 0.16s ease, transform 0.1s ease;
}
.btn:active:not(:disabled) {
  transform: translateY(1px);
}
.btn:disabled {
  opacity: 0.55;
  cursor: progress;
}
.btn-primary {
  background: linear-gradient(180deg, #5fa2ff, #3f82ee);
  color: #fff;
  box-shadow: 0 6px 18px rgba(50, 115, 235, 0.28);
}
.btn-primary:hover {
  background: linear-gradient(180deg, #6dabff, #4a8cf5);
}
.btn-quiet {
  background: var(--surface-raised);
  border-color: var(--border-strong);
  color: var(--text-soft);
}
.btn-quiet:hover {
  background: #1f2936;
  color: #fff;
}
.btn-secondary {
  background: var(--accent-soft);
  border-color: rgba(91, 157, 255, 0.32);
  color: #bcd8ff;
}
.btn-secondary:hover:not(:disabled) {
  background: rgba(91, 157, 255, 0.22);
}
.btn:focus-visible,
.seg:focus-visible,
select:focus-visible {
  outline: 2px solid #8cc0ff;
  outline-offset: 2px;
}
.banner {
  margin: 0;
  padding: 10px 14px;
  border-radius: 12px;
  border: 1px solid rgba(255, 133, 133, 0.35);
  background: rgba(255, 133, 133, 0.1);
  color: #ffc2c2;
  font-size: 13px;
  white-space: pre-wrap;
}
.workspace {
  flex: 1;
  min-height: 0;
  display: grid;
  grid-template-columns: minmax(0, 1fr) minmax(290px, 350px);
  gap: 16px;
  align-items: stretch;
}
.stage-card {
  display: flex;
  flex-direction: column;
  gap: 12px;
  min-width: 0;
  padding: 16px;
  border-radius: var(--radius);
  border: 1px solid var(--border);
  background: linear-gradient(180deg, rgba(24, 33, 45, 0.92), rgba(18, 25, 35, 0.92));
}
.stage-head {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  justify-content: space-between;
  gap: 10px 16px;
}
.stage-title {
  min-width: 0;
}
.stage-title h2 {
  margin: 0;
  font-size: 15px;
  font-weight: 650;
}
.stage-title p {
  margin: 3px 0 0;
  color: var(--muted);
  font-size: 12.5px;
  overflow-wrap: anywhere;
}
.quality {
  display: inline-flex;
  gap: 2px;
  padding: 3px;
  border-radius: 10px;
  border: 1px solid var(--border);
  background: var(--surface-inset);
}
.seg {
  padding: 6px 12px;
  border: 0;
  border-radius: 8px;
  background: transparent;
  color: var(--muted);
  font: inherit;
  font-size: 12.5px;
  font-weight: 600;
  cursor: pointer;
  transition: background 0.16s ease, color 0.16s ease;
}
.seg:hover {
  color: var(--text);
}
.seg.active {
  background: var(--accent);
  color: #081220;
  font-weight: 700;
}
.stage {
  position: relative;
  flex: 1;
  min-height: 260px;
  display: flex;
  align-items: center;
  justify-content: center;
  overflow: hidden;
  border-radius: 12px;
  border: 1px solid rgba(151, 170, 196, 0.1);
  background: radial-gradient(120% 120% at 50% 0%, #16202c 0%, #0a0f16 65%);
}
.stage img {
  display: block;
  width: auto;
  height: auto;
  max-width: 100%;
  max-height: 100%;
  object-fit: contain;
}
.stage-empty {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 6px;
  max-width: 340px;
  padding: 28px 24px;
  text-align: center;
}
.stage-empty-icon {
  width: 48px;
  height: 48px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  margin-bottom: 4px;
  border-radius: 14px;
  border: 1px solid rgba(91, 157, 255, 0.2);
  background: rgba(91, 157, 255, 0.1);
  color: #7fb4ff;
}
.stage-empty-icon svg {
  width: 24px;
  height: 24px;
}
.empty-title {
  margin: 0;
  font-size: 15px;
  font-weight: 600;
  color: var(--text-soft);
}
.empty-hint {
  margin: 0;
  font-size: 12.5px;
  line-height: 1.6;
  color: var(--muted);
}
.stage-foot {
  margin: 0;
  font-size: 12px;
  color: var(--muted);
}
.side {
  display: flex;
  flex-direction: column;
  gap: 12px;
  min-width: 0;
}
.panel {
  min-width: 0;
  padding: 16px;
  border-radius: var(--radius);
  border: 1px solid var(--border);
  background: var(--surface);
}
.panel h2 {
  margin: 0;
  font-size: 14px;
  font-weight: 650;
}
.panel-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  margin-bottom: 12px;
}
.chip {
  padding: 3px 9px;
  border-radius: 999px;
  border: 1px solid var(--border);
  background: var(--surface-raised);
  color: var(--muted);
  font-size: 11.5px;
  font-weight: 600;
  white-space: nowrap;
}
.chip-ok {
  color: #a9f0d5;
  border-color: rgba(69, 214, 160, 0.3);
  background: rgba(69, 214, 160, 0.1);
}
.chip-danger {
  color: #ffc0c0;
  border-color: rgba(255, 133, 133, 0.32);
  background: rgba(255, 133, 133, 0.1);
}
.chip-live {
  color: #bcd8ff;
  border-color: rgba(91, 157, 255, 0.3);
  background: var(--accent-soft);
}
.qr {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 10px;
  margin: 0;
}
.qr-frame {
  width: 176px;
  height: 176px;
  padding: 8px;
  display: flex;
  align-items: center;
  justify-content: center;
  border-radius: 14px;
  background: #fff;
  box-shadow: 0 10px 28px rgba(0, 0, 0, 0.35);
}
.qr-frame img {
  display: block;
  width: 100%;
  height: 100%;
  object-fit: contain;
}
.qr-note {
  margin: 0;
  padding: 12px;
  color: #3b4658;
  font-size: 12px;
  line-height: 1.5;
  text-align: center;
}
.qr-note.error-text {
  color: #b42318;
}
.qr figcaption {
  color: var(--muted);
  font-size: 12px;
  text-align: center;
}
.field {
  display: flex;
  flex-direction: column;
  gap: 6px;
  margin-top: 14px;
  color: var(--muted);
  font-size: 12px;
}
.field select {
  width: 100%;
  padding: 8px 10px;
  border-radius: 10px;
  border: 1px solid var(--border-strong);
  background: var(--surface-inset);
  color: var(--text);
  font: inherit;
  font-size: 13px;
}
.facts {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px;
  margin: 14px 0 0;
}
.facts > div,
.metrics > div {
  min-width: 0;
  padding: 10px 12px;
  border-radius: 10px;
  border: 1px solid var(--border);
  background: var(--surface-inset);
}
.facts .fact-wide,
.metrics .metric-wide {
  grid-column: 1 / -1;
}
.facts dt,
.metrics dt {
  margin-bottom: 3px;
  color: var(--muted);
  font-size: 11.5px;
}
.facts dd {
  margin: 0;
  color: var(--text);
  font-size: 14px;
  overflow-wrap: anywhere;
}
.facts .mono {
  font-family: 'Cascadia Code', 'JetBrains Mono', Consolas, monospace;
  font-size: 13px;
  letter-spacing: 0.01em;
}
.facts .code {
  font-family: 'Cascadia Code', 'JetBrains Mono', Consolas, monospace;
  font-size: 20px;
  font-weight: 700;
  letter-spacing: 0.14em;
  color: var(--warn);
}
.metrics {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px;
  margin: 0;
}
.metrics dd {
  margin: 0;
  font-size: 15px;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
  overflow-wrap: anywhere;
}
.metrics .unit {
  margin-left: 2px;
  color: var(--muted);
  font-size: 11.5px;
  font-weight: 500;
}
.steps {
  display: flex;
  flex-direction: column;
  gap: 10px;
  margin: 0;
  padding: 0;
  list-style: none;
  counter-reset: step;
}
.steps li {
  display: flex;
  gap: 10px;
  color: var(--text-soft);
  font-size: 12.5px;
  line-height: 1.6;
  counter-increment: step;
}
.steps li::before {
  content: counter(step);
  flex: none;
  width: 20px;
  height: 20px;
  margin-top: 1px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  border-radius: 50%;
  background: var(--accent-soft);
  color: #9cc6ff;
  font-size: 11.5px;
  font-weight: 700;
}
.hint {
  margin: 8px 0 0;
  color: var(--muted);
  font-size: 12.5px;
  line-height: 1.6;
}
.note {
  margin: 10px 0 0;
  padding: 8px 10px;
  border-radius: 9px;
  background: var(--accent-soft);
  color: #bcd8ff;
  font-size: 12px;
  line-height: 1.55;
  overflow-wrap: anywhere;
}
.vcam-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
  margin-top: 12px;
}
.vcam-state {
  margin: 10px 0 0;
  color: var(--text-soft);
  font-size: 13px;
  line-height: 1.55;
  overflow-wrap: anywhere;
}
.tip {
  color: var(--muted);
  font-size: 12px;
}
.error-text {
  color: var(--danger);
}
.panel-error {
  margin: 0;
  border-color: rgba(255, 133, 133, 0.35);
  background: rgba(255, 133, 133, 0.08);
  color: #ffc2c2;
  font-size: 12.5px;
  white-space: pre-wrap;
}
@media (max-width: 920px) {
  .workspace {
    grid-template-columns: 1fr;
  }
  .stage {
    flex: none;
    width: 100%;
    min-height: 240px;
    aspect-ratio: 16 / 9;
  }
}
@media (max-width: 560px) {
  .app-shell {
    gap: 12px;
    padding: 14px 12px 20px;
  }
  .topbar-actions {
    width: 100%;
    justify-content: space-between;
  }
  .qr-frame {
    width: 156px;
    height: 156px;
  }
  .stage {
    min-height: 200px;
    aspect-ratio: 4 / 3;
  }
}
@media (prefers-reduced-motion: reduce) {
  .status-pill.is-waiting .status-dot {
    animation: none;
  }
  .btn,
  .seg {
    transition: none;
  }
}
</style>
