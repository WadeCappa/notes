package httpx

import (
	"compress/gzip"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const minCompressBytes = 512

var gzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(io.Discard)
	},
}

// Compress gzips HTTP response bodies of at least 512 bytes when the client
// accepts gzip encoding. Streaming (text/event-stream), already-encoded, HEAD,
// and bodyless status responses pass through untouched.
func Compress(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addVaryAcceptEncoding(w.Header())
		if r.Method == http.MethodHead || !acceptsGzip(r.Header) {
			next.ServeHTTP(w, r)
			return
		}

		g := &gzipResponseWriter{rw: w}
		finished := false
		defer func() {
			if !finished {
				g.releaseGzip()
				return
			}
			g.finish()
		}()
		next.ServeHTTP(g, r)
		finished = true
	})
}

func addVaryAcceptEncoding(h http.Header) {
	for _, value := range h.Values("Vary") {
		for _, part := range strings.Split(value, ",") {
			token := strings.TrimSpace(part)
			if token == "*" || strings.EqualFold(token, "Accept-Encoding") {
				return
			}
		}
	}
	h.Add("Vary", "Accept-Encoding")
}

func acceptsGzip(header http.Header) bool {
	var explicitAccepted, explicitDisabled bool
	var wildcardAccepted, wildcardDisabled bool

	for _, value := range header.Values("Accept-Encoding") {
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			coding, params, hasParams := strings.Cut(part, ";")
			coding = strings.TrimSpace(coding)

			var isGzip, isWildcard bool
			switch {
			case strings.EqualFold(coding, "gzip"), strings.EqualFold(coding, "x-gzip"):
				isGzip = true
			case coding == "*":
				isWildcard = true
			default:
				continue
			}

			q := 1.0
			if hasParams {
				var ok bool
				q, ok = parseQuality(params)
				if !ok {
					continue
				}
			}

			if isGzip {
				if q == 0 {
					explicitDisabled = true
				} else {
					explicitAccepted = true
				}
			} else if isWildcard {
				if q == 0 {
					wildcardDisabled = true
				} else {
					wildcardAccepted = true
				}
			}
		}
	}

	if explicitDisabled {
		return false
	}
	if explicitAccepted {
		return true
	}
	return wildcardAccepted && !wildcardDisabled
}

func parseQuality(params string) (float64, bool) {
	q := 1.0
	seenQ := false
	for _, param := range strings.Split(params, ";") {
		param = strings.TrimSpace(param)
		if param == "" {
			continue
		}
		key, rawVal, ok := strings.Cut(param, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") {
			continue
		}
		if seenQ {
			return 0, false
		}
		seenQ = true
		val, err := strconv.ParseFloat(strings.TrimSpace(rawVal), 64)
		if err != nil || val < 0 || val > 1 || math.IsNaN(val) {
			return 0, false
		}
		q = val
	}
	return q, true
}

func isEventStream(contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream")
}

type gzipResponseWriter struct {
	rw             http.ResponseWriter
	buf            []byte
	gz             *gzip.Writer
	status         int
	wroteHeader    bool
	explicitHeader bool
	decided        bool
	compress       bool
}

func (g *gzipResponseWriter) Header() http.Header {
	return g.rw.Header()
}

func (g *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return g.rw
}

func (g *gzipResponseWriter) shouldBypass(status int) bool {
	if status == http.StatusSwitchingProtocols || status == http.StatusNoContent || status == http.StatusNotModified {
		return true
	}
	if g.rw.Header().Get("Content-Encoding") != "" {
		return true
	}
	return isEventStream(g.rw.Header().Get("Content-Type"))
}

func (g *gzipResponseWriter) WriteHeader(status int) {
	if g.wroteHeader {
		return
	}
	if status >= 100 && status < 200 && status != http.StatusSwitchingProtocols {
		g.rw.WriteHeader(status)
		return
	}
	g.status = status
	g.wroteHeader = true
	g.explicitHeader = true
	if g.shouldBypass(status) {
		g.decided = true
		g.compress = false
		addVaryAcceptEncoding(g.rw.Header())
		g.rw.WriteHeader(status)
	}
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if g.decided {
		if g.compress {
			return g.gz.Write(p)
		}
		return g.rw.Write(p)
	}

	if !g.wroteHeader {
		g.wroteHeader = true
		g.status = http.StatusOK
		if g.shouldBypass(g.status) {
			g.decided = true
			g.compress = false
			addVaryAcceptEncoding(g.rw.Header())
			return g.rw.Write(p)
		}
	}

	if len(g.buf)+len(p) < minCompressBytes {
		g.buf = append(g.buf, p...)
		return len(p), nil
	}

	if err := g.startCompress(p); err != nil {
		return 0, err
	}
	return g.gz.Write(p)
}

func (g *gzipResponseWriter) startCompress(first []byte) error {
	g.decided = true
	g.compress = true

	if _, hasType := g.rw.Header()["Content-Type"]; !hasType {
		var sample [minCompressBytes]byte
		n := copy(sample[:], g.buf)
		if n < len(sample) {
			n += copy(sample[n:], first)
		}
		g.rw.Header().Set("Content-Type", http.DetectContentType(sample[:n]))
	}
	addVaryAcceptEncoding(g.rw.Header())
	g.rw.Header().Del("Content-Length")
	g.rw.Header().Set("Content-Encoding", "gzip")

	status := g.status
	if status == 0 {
		status = http.StatusOK
	}
	g.rw.WriteHeader(status)

	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(g.rw)
	g.gz = gz

	if len(g.buf) > 0 {
		buf := g.buf
		g.buf = nil
		if _, err := gz.Write(buf); err != nil {
			return err
		}
	}
	return nil
}

func (g *gzipResponseWriter) flushRaw() error {
	g.decided = true
	g.compress = false
	addVaryAcceptEncoding(g.rw.Header())
	if g.explicitHeader || (g.wroteHeader && len(g.buf) == 0) {
		status := g.status
		if status == 0 {
			status = http.StatusOK
		}
		g.rw.WriteHeader(status)
	}
	if len(g.buf) > 0 {
		buf := g.buf
		g.buf = nil
		if _, err := g.rw.Write(buf); err != nil {
			return err
		}
	}
	return nil
}

func (g *gzipResponseWriter) Flush() {
	if err := g.FlushError(); err != nil {
		log.Printf("flushing response: %v", err)
	}
}

func (g *gzipResponseWriter) FlushError() error {
	if !g.decided {
		g.wroteHeader = true
		if g.status == 0 {
			g.status = http.StatusOK
		}
		if err := g.flushRaw(); err != nil {
			return err
		}
	} else if g.compress && g.gz != nil {
		if err := g.gz.Flush(); err != nil {
			return err
		}
	}
	err := http.NewResponseController(g.rw).Flush()
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}

func (g *gzipResponseWriter) finish() {
	if g.gz != nil {
		if err := g.gz.Close(); err != nil {
			log.Printf("closing gzip writer: %v", err)
		}
		g.releaseGzip()
		return
	}
	if !g.decided {
		if err := g.flushRaw(); err != nil {
			log.Printf("writing uncompressed response: %v", err)
		}
	}
}

func (g *gzipResponseWriter) releaseGzip() {
	if g.gz == nil {
		return
	}
	g.gz.Reset(io.Discard)
	gzipWriterPool.Put(g.gz)
	g.gz = nil
}
