# staticpack

**English** | [简体中文](README.zh-CN.md)

`staticpack` packs a directory of static assets into a seekable archive. Each asset is stored as an independent gzip member. At runtime, the precompressed data can be sent directly to clients that accept gzip, or streamed and decompressed for other clients.

The packer and server use the same archive format. Its index records each file's path, offset, compressed size, uncompressed size, and MIME type.

## Install the command-line tool

Install the latest version:

```sh
go install github.com/iotopo/staticpack/cmd/staticpack@latest
```

You can also clone the repository and install from source:

```sh
go install ./cmd/staticpack
```

## Pack static assets

Pack a directory into a file:

```sh
staticpack -src ./static -out ./static.pack
```

The output file must be outside the source directory. The tool creates the output directory, writes to a temporary file, and then replaces the target file.

You can also pack each immediate subdirectory under a root directory:

```sh
staticpack -root ./dist/statics
```

For example, given this directory structure:

```text
dist/statics/
├── alert/
├── iot/
└── visual/
```

The command creates `dist/statics/alert.pack`, `dist/statics/iot.pack`, and `dist/statics/visual.pack`, alongside their corresponding source directories.

Run `staticpack -h` to see all options. `-root` cannot be combined with `-src` or `-out`.

## Serve static assets with Gin

The following example embeds the pack in a Go program and mounts its assets at `/console`:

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

`static.pack` must be in the same directory as the Go source file containing `//go:embed`, or match the relative path in the directive. Call `Open` and `Register` before the router starts handling requests, and keep the returned `Archive` available for the lifetime of the server.

`Register(router, mountPrefix, registerRoot)` registers GET and HEAD routes for files and directory indexes in the archive. With an empty `mountPrefix`, assets are served from the site root. For example, `/console` serves paths such as `/console/index.html` and `/console/assets/...`. If `registerRoot` is `true` and the archive contains `index.html`, `/` is also mapped to that file.

If your application needs to serve the SPA entry point for unknown frontend routes, call `Serve` from your own `NoRoute` handler:

```go
archive.Serve(c, "index.html")
```

## HTTP behavior and resource usage

- When the client's `Accept-Encoding` allows gzip, the server streams the gzip member stored in the pack without decompressing and recompressing it.
- When gzip is not negotiated, the server streams the decompressed content.
- Responses include `Vary: Accept-Encoding` and preserve existing `Vary` values.
- Files are not loaded entirely into memory. The archive index is read when the archive is opened and is limited to 16 MiB and 100,000 files.
- Each `Archive` handles up to 32 resource streams concurrently by default. Set a different limit with `staticpack.WithMaxStreams(n)`, where `n` must be greater than zero. Requests wait up to 10 seconds for a stream by default. Set a different wait limit with `staticpack.WithStreamAcquireTimeout(d)`, where `d` must be greater than zero. Requests that time out receive HTTP 503.
- The archive currently serves GET and HEAD requests. A missing asset returns HTTP 404.

### What the stream limit affects

The stream limit is the number of resource responses that a single `Archive` instance can handle at the same time.

- A `GET` request holds one stream until its response finishes.
- A `HEAD` request does not use a stream.
- For gzip responses, the server sends the compressed data already stored in the archive.
- For non-gzip responses, the server decompresses while sending. These requests usually hold a stream longer and use more CPU.
- Each `Archive` instance has its own limit; instances do not share stream slots.
- When all streams are busy, new requests wait. A request receives HTTP 503 if it cannot get a stream before the wait timeout.

### Choosing parameter values

Start with the defaults: up to 32 concurrent streams and a wait of up to 10 seconds.

- **Low-traffic services:** Keep the defaults.
- **High static-asset concurrency:** If CPU, disk, and network capacity are available, raise `maxStreams` gradually, for example to 64 or 128.
- **Many large files or clients that rarely accept gzip:** Requests hold streams longer, and non-gzip responses use more CPU. Consider lowering `maxStreams` to keep static requests from exhausting server resources.
- **Wait timeout too short:** Traffic bursts are more likely to produce HTTP 503 responses.
- **Wait timeout too long:** Requests can queue for a long time and keep connections occupied.

Start with the defaults and adjust based on CPU usage, disk throughput, response latency, and the number of 503 responses. `maxStreams` controls how many requests can be served at once; `streamAcquireTimeout` controls how long a request can wait in the queue. Set both with your service's request timeout in mind.

Runtime diagnostics use the `staticpack.Logger` interface. The default is `staticpack.NopLogger`, which discards messages. To enable or customize logging, pass a logger implementing `Errorf`, `Warningf`, `Infof`, and `Debugf` to `Open`:

```go
archive, err := staticpack.Open(staticFS, "static.pack", staticpack.WithLogger(logger))
```

## Archive format

A pack file consists of a fixed signature, an independent gzip member for each file, a JSON index, and footer data locating the index. File data can be read by offset, so the full archive does not need to be decompressed or loaded into memory. The command-line tool in this module creates the format, and `staticpack.Open` reads it.
