# 原版 SmokePing 图标资源

本目录保存从原版 SmokePing 2.9.0 发布包与官网取回的图片素材，并在 Web UI 中按原版位置引用。

## 来源与用途

| 文件 | 原版来源 | 规格 | 本站用途 |
|---|---|---|---|
| `smokeping.png` | `smokeping-2.9.0.tar.gz` 中 `lib/Smokeping.pm` 内嵌 UUENC 块解码（原版运行时写入 `imgcache/smokeping.png`） | 100×30 PNG | 页头品牌与页脚 logo |
| `rrdtool.png` | 同一文件内嵌 UUENC 块（`imgcache/rrdtool.png`） | 100×30 PNG | 页脚 logo |
| `favicon.png` | 官网 `https://oss.oetiker.ch/smokeping/favicon.png` | 16×16 PNG | `<link rel="icon">` |
| `marqueeHoriz.gif` | 发布包 `htdocs/js/cropper/marqueeHoriz.gif` | 1125 B GIF | 原版图片裁剪控件把手；Go 版无 cropper，仅存档，不在 UI 加载 |
| `marqueeVert.gif` | 发布包 `htdocs/js/cropper/marqueeVert.gif` | 1141 B GIF | 同上 |

`smokeping.png`、`rrdtool.png`、`favicon.png` 同时放置在 `internal/web/static/` 并通过 `//go:embed static/*` 打包进二进制。

原版页脚位置为（`lib/Smokeping.pm`）：

- RRDtool logo 链接 `https://oss.oetiker.ch/rrdtool/`
- SmokePing logo 链接 `https://oss.oetiker.ch/smokeping/`（原版窄幅页脚使用 `counter.cgi/<version>` 计数链接，本站改为站点主页链接）

## SHA-256

```text
e2633efda474dcf7f3dff7d74e16b65904bee09e85b22fe85a3cda179e3f74fb  favicon.png
db2df2204cb2ecfa82e6a3155c79173747a0fe74820eb0726f84402fd96625ed  marqueeHoriz.gif
827f39697994a08718fc2a86b5da07cdf945d8d6b25e6ae3eb642e7d8a8d5bb2  marqueeVert.gif
f3755751bd3dcb8d14cd4b5532de5fdc71148745ce4a8a27ec23f3ab5fed581d  rrdtool.png
224da3b2a3a0f3e1b0a103ea113f68912dc6f19a7e77db7cc47f7dd64f08687d  smokeping.png
```

## 许可

SmokePing 由 Tobias Oetiker 及其他贡献者开发，以 GNU GPL v2 或更高版本发布（见发布包 `COPYRIGHT` / `LICENSE`）。上述图片随项目一同分发；本站点保留了原版 GPL 许可声明。RRDtool logo 仅作为原版项目资源引用，并不表示本站依赖或使用 RRDtool。

## 不属于项目图标

官网 `demo.png`、`doc/reading_overview.png`、`doc/reading_detail.png`、`doc/reading_multihost.png` 属于文档示例图，不在 UI 中引用；图表视觉对齐的参考见本目录其他说明。
