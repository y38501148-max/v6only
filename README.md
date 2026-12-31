# V6Only

[Windows 2.4.0](docs/2.4.0.md) 修复快速启动后后台服务无法恢复的问题。桌面端可以留在 BitLocker 数据盘，服务和运行所需的文件安装在系统的 Program Files 目录。

2.3.0 修复公网域名间歇性漏查 AAAA 的问题。严格模式下，近期查到过 IPv6 或多个入口返回不同 CDN 别名时，本轮漏查会暂停连接。站点检测可展开查看各入口的结果。[查看升级说明](docs/2.3.0.md) · [版本提示和连接参数热更新](docs/update-notices.md)

IPv6 转发与流量记录工具，提供 macOS、Android 和 Windows 桌面/移动应用。

[Windows 2.4.0](https://github.com/y38501148-max/v6only/releases/tag/v2.4.0) · [Android 和 macOS 2.3.0](https://github.com/y38501148-max/v6only/releases/tag/v2.3.0) · [Android 使用说明](android/README.md) · [桌面版说明](desktop/README.md)

| 平台 | 安装包 | 支持范围 |
| --- | --- | --- |
| macOS | DMG | Apple Silicon，macOS 12+；当前控制器面向 BUAA 校园 Wi-Fi/en0 |
| Android | APK | Android 10+，arm64-v8a / x86_64 |
| Windows | MSI | Windows 10 1903+ / Windows 11，x64 |

安装后开启连接，可查看当前连接使用的实际 IPv4/IPv6 地址，并按时间段查看上传、下载及总流量，导出 CSV。关闭窗口后后台继续运行；在应用内停止连接会恢复系统网络。

## 网络行为

默认严格转发。识别到域名并查到 AAAA 时，只连接 IPv6。网络 DNS 正常返回空 AAAA 时，若没有近期 IPv6 记录且别名没有冲突，则允许 IPv4。打开回退开关后，IPv6 建连失败也可改用 IPv4。公网补充 DNS 用于发现其他 CDN 的 IPv6 节点，校园域名保留网络 DNS。可为必须使用 IPv6 的下载域名配置 `ipv6` 规则。

轻量模式由系统和应用选择业务连接协议，无法保证只使用 IPv6。IPv4 直连、回退和轻量模式都可能产生计费流量。

macOS 保留现有的 7890 本机 HTTP 代理，支持 IPv4/IPv6 回环；代理的公网出口由原代理决定。Android 和 Windows 对 ChatGPT / OpenAI 使用直接 IPv4 例外。工具不会提供额外的跨地区代理服务。其他 VPN、加密代理、ECH 或无法识别域名的连接有相应限制，详见平台说明。

流量记录为经过核心的实际套接字字节，按 IPv4/IPv6 和上传/下载拆分。SQLite 历史在停止连接后保留；自定义时间范围为左闭右开。记录不含 IP/链路层报头和重传，不能直接当作运营商或校园计费账单。

## 安卓后台设置

识别华为、荣耀、小米 / Redmi / POCO、iQOO、vivo、OPPO、一加、realme、三星，提供各品牌的自启动/后台管理入口以及通用电池优化、VPN 和应用设置入口。系统版本不同可能禁止厂商页面直接打开，此时会回到应用设置。开机恢复、START_STICKY、网络恢复和系统始终开启 VPN 均支持；首次 VPN 授权及厂商后台权限需要在手机上由用户设置。

华为仅指支持 Android APK 的 EMUI / HarmonyOS 系统；纯 HarmonyOS NEXT 不支持本 APK。厂商权限不能由普通应用自行授权，也不能保证在系统强制停止、厂商清理或未开放后台权限时持续运行。

## 开发和验证

Go 核心位于 `core/`，Tauri 2 桌面界面位于 `desktop/`，Android 原生界面与 VpnService 位于 `android/`。Windows 使用 Wintun；MSI 注册本机后台服务，卸载时停止服务并恢复应用接管的 DNS、路由。

```sh
cd core
go test -race ./...
go vet ./...
cd ..
python3 -m unittest discover -s tests -p test_macos.py
bash android/test.sh
node --check desktop/ui/app.js
node --test desktop/tests/*.test.cjs
```

macOS 构建：`bash scripts/build-desktop-macos.sh`。Android 构建：`bash android/build-apk.sh`，需要 JDK 17+、SDK API 36、NDK 29；正式发布可以通过 `V6ONLY_KEYSTORE`、`V6ONLY_STORE_PASSWORD`、`V6ONLY_KEY_PASSWORD` 指定签名密钥。密钥不进入 Git。

Windows 构建：在 Windows 上执行 `scripts/build-desktop-windows.ps1`，需要 Go、Rust MSVC 和 Node。GitHub Actions 提供 MSI 构建，以及实际安装、后台服务 IPC、Wintun、流量持久化和卸载恢复验证。仅一次性 CI 虚拟机运行修改网络的集成测试。

当前 macOS 应用使用本地签名，尚未完成 Apple 公证；Windows MSI 尚无发行者代码签名证书。下载后请核对 Release 附带的 SHA256 校验值。源码采用 MIT；第三方依赖遵循各自许可证，Windows 安装包包含 Wintun 许可证。
