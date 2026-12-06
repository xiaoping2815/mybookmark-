# 项目介绍页（GitHub Pages）

`docs/` 目录是本项目官网的源文件，通过 GitHub Pages 发布（来源：`main` 分支的 `/docs` 目录）。

- `index.html` — 落地页
- `assets/site.css` — 样式
- `screenshots/*.svg` — 界面示意图（矢量，清晰且体积小）

## 替换为真实截图

用你本机的 `browser_*` 工具（或其他方式）截取真实界面 PNG/JPG，按下面命名放进 `screenshots/`，
然后修改 `index.html` 中 `<img>` 的 `src` 后缀即可：

| 文件 | 对应页面 |
| --- | --- |
| `hero.png` | 首页主图（书签列表） |
| `bookmarks.png` | 书签列表 |
| `clipboard.png` | 剪贴板 |
| `settings.png` | 设置页 |
| `extension.png` | 浏览器扩展弹窗 |
| `privacy.png` | 数据归属结构图 |

> 截图前请先登录，避免把真实数据/密钥拍进去；建议用测试账号与脱敏数据。

发布：推送到 `xiaoping2815/mybookmark-` 的 `main` 分支后，GitHub Pages 自动更新。
