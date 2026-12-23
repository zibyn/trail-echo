# 产品更名为山应 / Trail Echo，仓库改为 trail-echo，保留 Android 包名

产品中文名改为「山应」，英文名改为「Trail Echo」，取代 [ADR 0008](0008-product-name-and-package.md) 中的产品名。桌面名称按系统语言显示「山应」「山應」或「Trail Echo」。中文界面和队伍邀请用「山应」，GPX 的 `creator` 和 API 标题用英文名。

## Consequences

- Gradle 工程名改为 `trail-echo`，Go 模块改为 `trail-echo/server`。本地构建、发布和应用内下载的 APK 文件名统一以 `trail-echo-` 开头。
- 按 [ADR 0014](0014-code-name-follows-product-stars-trail.md) 保留 `com.starsdom.trail` 和原有签名，已安装的用户可以覆盖升级。
- GitHub 仓库改为 [zibyn/trail-echo](https://github.com/zibyn/trail-echo)。应用内更新、邀请链接和发版脚本都使用新地址。旧版 App 通过 GitHub 的重定向获取更新，原仓库名不要复用。
- 服务端域名、镜像和存储配置不变。
