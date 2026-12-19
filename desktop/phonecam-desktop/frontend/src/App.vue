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
  <main class="page">
    <header class="bar">
      <h1>PhoneCam</h1>
      <div class="actions">
        <button v-if="!listening" class="btn" @click="start">开始监听</button>
        <button v-else class="btn ghost" @click="stop">停止</button>
      </div>
    </header>
    <p v-if="message" class="error">{{ message }}</p>

    <section v-if="waiting && receiver" class="pairing">
      <div class="pairing-main">
        <p class="lead">在手机上打开 PhoneCam，扫右边的二维码连接，或者把下面三项填进去：</p>
        <label v-if="addresses.length > 1" class="pick">
          <span>选择用来连接的地址</span>
          <select v-model="selectedAddress">
            <option v-for="a in addresses" :key="a" :value="a">{{ a }}</option>
          </select>
        </label>
        <dl class="facts">
          <div>
            <dt>地址</dt>
            <dd>{{ selectedAddress || '（没找到局域网地址）' }}</dd>
          </div>
          <div>
            <dt>端口</dt>
            <dd>{{ receiver.port }}</dd>
          </div>
          <div>
            <dt>配对码</dt>
            <dd class="code">{{ receiver.code }}</dd>
          </div>
        </dl>
        <p v-if="status?.usb" class="usb-line">{{ status.usb }}</p>
      </div>
      <figure class="qr">
        <img v-if="qrSrc" :src="qrSrc" alt="手机扫码连接的二维码" />
        <p v-else-if="qrError" class="qr-note error">{{ qrError }}</p>
        <p v-else class="qr-note">二维码生成中…</p>
        <figcaption>手机扫码连接</figcaption>
      </figure>
    </section>

    <div v-if="listening && receiver" class="quality">
      <span class="label">画质</span>
      <button
        class="seg"
        :class="{ active: receiver.quality?.width === 1280 }"
        @click="setQuality(1280, 720)"
      >
        720p · 约 3 Mbps
      </button>
      <button
        class="seg"
        :class="{ active: receiver.quality?.width === 1920 }"
        @click="setQuality(1920, 1080)"
      >
        1080p · 约 6 Mbps（实际 1920×1072）
      </button>
      <span v-if="connected" class="tip">切换后会议软件需要重新选一次 PhoneCam</span>
    </div>

    <section class="stage">
      <img v-if="connected" :src="status?.previewUrl" alt="手机画面的预览" />
      <p v-else-if="waiting" class="placeholder">等待手机连接…</p>
      <p v-else class="placeholder">点“开始监听”，然后等着手机来连</p>
    </section>

    <footer v-if="status" class="stats">
      <span v-if="connected && receiver">
        {{ receiver.device || '手机' }}（{{ receiver.peer }}） · 收到 {{ receiver.fps.toFixed(1) }} 块/秒 ·
        {{ mbps(receiver.bitrate) }}<template v-if="receiver.latencyMs > 0">
          · 延迟约 {{ Math.round(receiver.latencyMs) }} 毫秒</template
        >
      </span>
      <span v-else-if="waiting">监听中，端口 {{ receiver?.port }}</span>
      <span v-else>没有在监听</span>
      <span v-if="connected && receiver">共收到 {{ receiver.receivedChunks }} 块，解出 {{ receiver.decodedFrames }} 帧</span>
      <template v-if="!vcamInstalled">
        <span class="vcam-action">
          <button class="link" :disabled="vcamBusy" @click="installVCam">
            {{ vcamBusy ? '等待管理员授权…' : '安装虚拟摄像头' }}
          </button>
          <span class="tip">首次安装需要一次管理员权限</span>
        </span>
      </template>
      <template v-else>
        <span v-if="status.virtualCam" :class="{ error: cameraUnavailable }">
          虚拟摄像头 PhoneCam：{{ status.virtualCam
          }}<template v-if="!cameraUnavailable">
            · {{ status.cameraInUse ? '有程序正在使用' : '还没有程序在用' }}
          </template>
        </span>
        <span class="vcam-action">
          <button class="link" :disabled="vcamBusy" @click="uninstallVCam">
            {{ vcamBusy ? '正在卸载…' : '卸载虚拟摄像头' }}
          </button>
        </span>
      </template>
      <span v-if="receiver?.lastError" class="error">{{ receiver.lastError }}</span>
    </footer>
  </main>
</template>

<style scoped>
.page {
  position: fixed;
  inset: 0;
  display: flex;
  flex-direction: column;
  background: #121216;
  color: #e8e8ec;
  font: 15px/1.5 system-ui, 'Microsoft YaHei', sans-serif;
}
.bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 12px 18px;
}
h1 {
  margin: 0;
  font-size: 18px;
}
.actions {
  display: flex;
  gap: 10px;
}
.btn {
  padding: 8px 16px;
  border: 0;
  border-radius: 8px;
  background: #2d7ff9;
  color: #fff;
  font: inherit;
  cursor: pointer;
}
.btn:hover {
  background: #1c66d6;
}
.btn.ghost {
  background: #33343a;
}
.btn.ghost:hover {
  background: #44454c;
}
.pairing {
  display: flex;
  align-items: flex-start;
  gap: 24px;
  padding: 6px 18px 14px;
}
.pairing-main {
  flex: 1;
  min-width: 0;
}
.pick {
  display: inline-flex;
  flex-direction: column;
  gap: 4px;
  margin-bottom: 10px;
  color: #888;
  font-size: 13px;
}
.pick select {
  padding: 4px 8px;
  border: 1px solid #444;
  border-radius: 6px;
  background: #15161a;
  color: #e8e8ec;
  font: inherit;
  font-size: 14px;
}
.qr {
  flex: none;
  margin: 0;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 4px;
}
.qr img {
  width: 150px;
  height: 150px;
  padding: 6px;
  border-radius: 8px;
  background: #fff;
}
.qr-note {
  width: 162px;
  height: 162px;
  margin: 0;
  padding: 8px;
  display: flex;
  align-items: center;
  justify-content: center;
  text-align: center;
  color: #666;
  font-size: 12px;
  border: 1px dashed #333;
  border-radius: 8px;
  box-sizing: border-box;
}
.qr figcaption {
  color: #888;
  font-size: 12px;
}
.quality {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  padding: 0 18px 10px;
  color: #aaa;
  font-size: 13px;
}
.quality .label {
  color: #888;
}
.seg {
  padding: 5px 12px;
  border: 1px solid #3a3b42;
  border-radius: 8px;
  background: #1b1c21;
  color: #ccc;
  font: inherit;
  font-size: 13px;
  cursor: pointer;
}
.seg:hover {
  background: #24252b;
}
.seg.active {
  border-color: #2d7ff9;
  background: #1d3b66;
  color: #fff;
}
.quality .tip {
  color: #666;
}
.lead {
  margin: 0 0 10px;
  color: #aaa;
}
.facts {
  display: flex;
  flex-wrap: wrap;
  gap: 12px 36px;
  margin: 0;
}
.facts dt {
  color: #888;
  font-size: 13px;
}
.facts dd {
  margin: 2px 0 0;
  font-size: 18px;
  font-variant-numeric: tabular-nums;
}
.facts .code {
  font-size: 30px;
  font-weight: 700;
  letter-spacing: 0.18em;
  color: #ffd166;
}
.usb-line {
  margin: 12px 0 0;
  color: #8fb3ff;
  font-size: 13px;
}
.stage {
  flex: 1;
  min-height: 0;
  margin: 0 18px;
  display: flex;
  align-items: center;
  justify-content: center;
  background: #000;
  border-radius: 10px;
  overflow: hidden;
}
.stage img {
  max-width: 100%;
  max-height: 100%;
  object-fit: contain;
}
.placeholder {
  color: #666;
}
.stats {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 24px;
  padding: 10px 18px 14px;
  color: #aaa;
  font-variant-numeric: tabular-nums;
}
.error {
  margin: 0;
  padding: 0 18px 8px;
  color: #ff8a80;
  white-space: pre-wrap;
}
.stats .error {
  padding: 0;
}
.vcam-action {
  display: inline-flex;
  align-items: center;
  gap: 8px;
}
.link {
  padding: 0;
  border: 0;
  background: none;
  color: #8fb3ff;
  font: inherit;
  cursor: pointer;
  text-decoration: underline;
}
.link:hover:not(:disabled) {
  color: #b9d0ff;
}
.link:disabled {
  opacity: 0.5;
  cursor: default;
}
.tip {
  color: #777;
  font-size: 12px;
}
</style>
