# PhoneCam

把 Android 手机的摄像头变成 Windows 电脑上的虚拟摄像头。自用工具，只做 Android + Windows，第一版没有声音。

- `phone/phonecam-phone`：手机端（Wails v3 + Vue 3）
- `desktop/phonecam-desktop`：电脑端（Wails v3 + Vue 3）
- `common/proto`：两端通信协议（一条 TCP 连接同时走 H.264 视频和控制消息，默认端口 17173）
- `desktop/phonecam-desktop/native/h264dec`：电脑端的 Media Foundation 解码助手（C++，编译成 `h264dec.dll`）

## 怎么用

### 电脑端

1. 启动后窗口显示本机地址、端口、配对码和二维码。多网卡时先在“选择用来连接的地址”里选手机能访问到的那一个。
2. 选画质：720p（约 3 Mbps）或 1080p（约 6 Mbps）。连上后也能切换。
3. 首次使用点“安装虚拟摄像头”，在系统弹出的管理员提示里点“是”；装到 `%LOCALAPPDATA%\phonecam\camera\` 并注册为“PhoneCam”。要移除就点“卸载虚拟摄像头”。
4. 在会议软件里选摄像头“PhoneCam”。关掉窗口只是收进托盘继续工作，右键托盘图标选“退出”才真正退出。
5. 底栏显示收到帧率、码率和“延迟约多少毫秒”。延迟指手机读出画面到电脑解码完成的耗时（含编码、传输、解码），不含摄像头采集延迟和屏幕刷新。

### 手机端

1. 打开 PhoneCam，按电脑端当前的连接方式选：
   - 无线连接：手机和电脑连同一个 Wi-Fi，填电脑上的地址、端口、配对码（或扫电脑上的二维码）。
   - 数据线连接：USB 线连电脑并打开“USB 调试”，电脑端会自动建好通道（`adb reverse`），手机上填配对码即可。
   - 扫码连接：扫电脑上的二维码，扫码时会临时用后置摄像头。
2. 推流中可以切换前后摄像头、开关镜像画面；竖着拿手机时画面会跟着方向。
3. 断线后手机端会自动重连（最多试 60 秒）；电脑端重启后需要重新扫码或填新的配对码。
4. 息屏推流做不了：实测手机熄屏后系统会停掉摄像头（画面变成 0 帧/秒）。现在的做法是推流期间保持屏幕常亮并调到最暗。

## 实测

环境：Pixel 3a（Android 11）、Windows 10。延迟是手机读出画面到电脑解码入内存的耗时，不含传感器采集和显示刷新。

- 720p：无线约 170 毫秒；数据线约 170 毫秒（目标：无线 ≤ 300、数据线 ≤ 200，达标）。
- 1080p：无线约 280–320 毫秒（基本达标，偶发尖峰）；数据线约 250–290 毫秒（超过 200 毫秒目标，主要是 1080p 编解码固定缓冲约 200 毫秒）。
- 这台手机的后置摄像头在 WebView 里最高只有约 20 帧/秒（前置 30 帧/秒正常），所以后置实际按 20 帧/秒推流；1080p 档实际编码尺寸是 1920×1072。
- 虚拟摄像头兼容性：无界面 Chrome、Edge、Firefox 打开网页调用 PhoneCam，三个浏览器都能读到 1280×720 的正常画面（约 18–22 帧/秒）。
- 连续推流约 40 分钟（1 小时测试中途叫停）：数据线 720p，全程 20 块/秒左右，不断流、不崩溃；电脑端内存 115 → 84 MB 后平稳，手机端内存 572 → 约 500 MB 后平稳。

## 已知限制

- 只支持 Android + Windows；没有声音；一次只连一台手机；不做开机自启、多摄像头、录像。
- 画面和配对码不加密，仅在可信局域网使用。
- 没有会议软件可用，兼容性用浏览器（WebRTC 取摄像头）代替验证。

## 构建

需要 Wails v3、Go、Node.js；电脑端另需 MSVC Build Tools；手机端另需 Android SDK。

```powershell
# 电脑端解码助手
MSBuild.exe desktop/phonecam-desktop/native/h264dec/h264dec.vcxproj -p:Configuration=Release -p:Platform=x64
Copy-Item desktop/phonecam-desktop/native/bin/x64/h264dec.dll desktop/phonecam-desktop/bin/h264dec.dll
# 电脑端
cd desktop/phonecam-desktop
wails3 task build

# 手机端（先编 Go 库，再打 APK）
cd phone/phonecam-phone
wails3 task android:build ARCH=arm64
wails3 task android:assemble:apk
```

Android 正式包统一使用自建签名：`E:\p\3-p\xiaofeishu.keystore`，alias `xiaofeishu`，口令从环境变量 `KEYSTORE_PASSWORD` / `KEY_ALIAS` / `KEY_PASSWORD` 或 `local.properties` 读取，不上传仓库。

## 自动构建

推送到 `master` 或在 GitHub Actions 页面手动运行 `Build` 工作流，会自动构建并上传两个产物：

- `PhoneCam-desktop-windows-x64`：`phonecam-desktop.exe` + `h264dec.dll`
- `PhoneCam-android-arm64-apk`：`phonecam-phone.apk`

Android 默认构建调试签名的 APK。要用统一签名的 release 包，在仓库 Settings → Secrets and variables → Actions 里添加 `ANDROID_KEYSTORE_BASE64`（keystore 文件的 base64 文本）、`KEYSTORE_PASSWORD`、`KEY_ALIAS`、`KEY_PASSWORD` 即可。
