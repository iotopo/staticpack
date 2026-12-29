# staticpack

[English](README.md) | **简体中文**

`staticpack` 将静态资源目录打包为一个可随机读取的归档文件。每个资源在包内单独保存为 gzip 成员，运行时可以直接把预压缩内容发给支持 gzip 的客户端，也可以流式解压后发送原始内容。

打包和服务端读取使用相同的包格式。包内索引记录文件路径、偏移、压缩长度、原始长度和 MIME 类型。

## 安装命令行工具

安装最新版：

```sh
go install github.com/iotopo/staticpack/cmd/staticpack@latest
```

安装后可以用 `staticpack` 命令打包资源。也可以克隆仓库后从源码安装：

```sh
go install ./cmd/staticpack
```

## 打包静态资源

将一个目录打包到指定文件：

```sh
staticpack -src ./static -out ./static.pack
```

输出文件必须放在源目录之外。工具会创建输出目录，并通过临时文件完成写入后再替换目标文件。

也可以将指定目录下的每个直接子目录分别打包：

```sh
staticpack -root ./dist/statics
```

例如目录结构如下：

```text
dist/statics/
├── alert/
├── iot/
└── visual/
```

命令会生成 `dist/statics/alert.pack`、`dist/statics/iot.pack` 和 `dist/statics/visual.pack`。每个子目录的包文件生成在该子目录的同级位置。

可通过 `staticpack -h` 查看参数。`-root` 不能和 `-src` 或 `-out` 同时使用。

## 在 Gin 中提供静态资源

下面示例将包嵌入 Go 程序，并把资源挂载到 `/console`：

```go
package api

import (
	"embed"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/iotopo/staticpack"
)

//go:embed static.pack
var staticFS embed.FS

func registerStatic(router *gin.Engine) error {
	archive, err := staticpack.Open(
		staticFS,
		"static.pack",
		staticpack.WithMaxStreams(64),
		staticpack.WithStreamAcquireTimeout(2*time.Second),
	)
	if err != nil {
		return err
	}

	archive.Register(router, "/console", false)
	return nil
}
```

`static.pack` 必须与包含 `//go:embed` 的 Go 源文件处于同一目录，或者使用匹配的相对路径。应在路由开始处理请求前调用 `Open` 和 `Register`，并让返回的 `Archive` 在服务期间保持可用。

`Register(router, mountPrefix, registerRoot)` 会为归档中的文件和目录索引注册 GET、HEAD 路由。`mountPrefix` 为空时资源挂在站点根路径；例如 `/console` 会提供 `/console/index.html`、`/console/assets/...` 等归档路径。`registerRoot` 为 `true` 且归档含有 `index.html` 时，还会将 `/` 映射到该文件。

如果应用需要把未知前端路由回退到 SPA 入口，可以在应用自己的 NoRoute 处理中调用：

```go
archive.Serve(c, "index.html")
```

## HTTP 与资源占用

- 客户端的 `Accept-Encoding` 支持 gzip 时，服务端直接流式发送包中已有的 gzip 成员，不会先解压再压缩。
- 未协商 gzip 时，服务端使用流式解压发送原始内容。
- 响应会带 `Vary: Accept-Encoding`，并保留已有的 `Vary` 值。
- 单个文件不会被整体读入内存。归档索引在打开时读取，最大支持 16 MiB、最多 100,000 个文件。
- 同一个 `Archive` 默认最多并行处理 32 个资源流；可通过 `staticpack.WithMaxStreams(n)` 调整，`n` 必须大于 0。等待并发额度默认最多 10 秒；可通过 `staticpack.WithStreamAcquireTimeout(d)` 调整，`d` 必须大于 0。超时返回 HTTP 503。
- 归档当前只支持 GET 和 HEAD。资源不在包内时返回 HTTP 404。

### stream 限制影响什么

`stream` 限制的是**同一个 `Archive` 实例同时处理的资源响应数**。

- `GET` 请求会占用一个 stream，直到响应发送完成。
- `HEAD` 请求不占用 stream。
- 客户端支持 gzip 时，服务端直接发送归档中已有的压缩数据。
- 客户端不支持 gzip 时，服务端需要边解压边发送，通常会占用更久，也会消耗更多 CPU。
- 不同 `Archive` 实例各自计算并发上限，互不共享。
- stream 已全部占用时，新请求会等待；超过等待时间仍没有空闲 stream，就返回 HTTP 503。

### 参数怎么设置

通常可以先使用默认值：最多 32 个并发 stream，最多等待 10 秒。

- **低并发服务**：保持默认值即可。
- **静态资源并发较高**：如果服务器的 CPU、磁盘和网络仍有余量，可以逐步提高 `maxStreams`，例如设置为 64 或 128。
- **大文件较多，或客户端很少使用 gzip**：每个请求占用 stream 的时间更长，非 gzip 请求还会增加 CPU 压力，可以降低 `maxStreams`，避免静态资源请求压满服务器。
- **等待超时太短**：突发流量更容易直接收到 503。
- **等待超时太长**：请求会长时间排队并占用连接。

建议先从默认值开始，根据 CPU、磁盘吞吐、响应延迟和 503 数量调整两个参数。`maxStreams` 控制同时处理多少请求，`streamAcquireTimeout` 控制请求最多排队多久；两者需要结合服务本身的请求超时一起设置。

运行时日志通过 `staticpack.Logger` 接口输出。默认使用不输出日志的 `staticpack.NopLogger`；需要启用或自定义日志时，在 `Open` 中传入实现了 `Errorf`、`Warningf`、`Infof` 和 `Debugf` 的 logger：

```go
archive, err := staticpack.Open(staticFS, "static.pack", staticpack.WithLogger(logger))
```

## 包格式

包文件由固定标识、各文件独立的 gzip 数据、JSON 索引和尾部索引定位信息组成。文件数据按偏移随机读取，因此无需解压整个归档，也无需将所有资源载入内存。该格式由本模块的命令行工具生成，并由 `staticpack.Open` 读取。
