# PlayerLogger 日志采集脚本

[PlayerLogger.js](PlayerLogger.js) 负责采集日志，并提供游戏内账号归属验证命令。

服务端安装时仍使用文件名 `PlayerLogger.js`，脚本内部的配置路径仍为 `plugins/PlayerLogger/config.json`。仓库目录名不会改变服务端安装路径。

统计系统通过 CSV 接入日志，前后端运行不依赖这个脚本的源码路径；使用原生 PlayerLogger 插件时，仍可按同一 CSV 格式接入。CSV 目录和部署配置见 [项目说明](../../README.md)。

## 游戏内账号归属验证

部署新版脚本后，支持玩家命令 /playerverify 验证码。它使用游戏服务器传入的真实玩家对象，在日志目录的 account-verification 子目录中写入专用证明。验证码不写进普通 CSV 或游戏聊天。游戏端与 Go 后端应同步时钟。

Go 后端沿用该服现有的 SMB 日志目录读取证明，也支持从本地 CSV 目录的同名子目录读取。请让 SMB 用户可以读取该子目录，保留游戏进程的写权限。普通玩家只需要运行游戏命令，无需文件系统权限。
