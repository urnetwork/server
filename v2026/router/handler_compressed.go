package router

// A compressed JSON answer (RFC 9110 §8.4, §12.5.3): gzip for a request whose
// Accept-Encoding takes it. The lb compresses only text/html (WriteResponse),
// so every other JSON answer goes out at its full size.

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026/session"
)

// a gzip writer's tables are about 800 KB, so they are reused
var gzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(io.Discard)
	},
}

// CompressedJsonFormatter returns a FormatFunction that writes result as JSON,
// with its length (WriteResponse), compressed with gzip when the request
// accepts that (AcceptsGzip) and it makes the answer smaller. It is for a
// public answer only. The size of a compressed answer tells about its content,
// so an answer that carries a secret, or one that repeats a part of the
// request beside anything private, must not use it.
func CompressedJsonFormatter[R any](w http.ResponseWriter, req *http.Request) FormatFunction[R] {
	return func(_ *session.ClientSession, result R) bool {
		body, err := json.Marshal(result)
		if err != nil {
			glog.Infof("[h]response encoding error (%T): %s\n", result, err)
			writeHttpError(w, UnexpectedErrorMessage, http.StatusInternalServerError)
			return true
		}
		header := w.Header()
		header.Set("Content-Type", "application/json")
		// a shared cache keeps one answer for each encoding
		header.Add("Vary", "Accept-Encoding")
		if AcceptsGzip(req) {
			if compressedBody, ok := gzipBody(body); ok {
				header.Set("Content-Encoding", "gzip")
				body = compressedBody
			}
		}
		if v := glog.V(2); v {
			v.Infof("[h]response (%T): %d bytes\n", result, len(body))
		}
		WriteResponse(w, http.StatusOK, body)
		return true
	}
}

// body compressed with gzip, or false when that is not smaller
func gzipBody(body []byte) ([]byte, bool) {
	writer := gzipWriterPool.Get().(*gzip.Writer)
	defer gzipWriterPool.Put(writer)
	var compressed bytes.Buffer
	writer.Reset(&compressed)
	if _, err := writer.Write(body); err != nil {
		return nil, false
	}
	if err := writer.Close(); err != nil {
		return nil, false
	}
	if len(body) <= compressed.Len() {
		return nil, false
	}
	return compressed.Bytes(), true
}

// AcceptsGzip reports whether the request's Accept-Encoding names gzip, with
// no weight of zero. "*" alone does not count: every client that means gzip
// names it.
func AcceptsGzip(req *http.Request) bool {
	for _, value := range req.Header.Values("Accept-Encoding") {
		for _, element := range strings.Split(value, ",") {
			coding, parameters, _ := strings.Cut(element, ";")
			if !strings.EqualFold(strings.TrimSpace(coding), "gzip") {
				continue
			}
			return acceptedWeight(parameters)
		}
	}
	return false
}

// Whether an Accept-Encoding element's parameters leave it accepted: a weight
// that is missing or above zero (RFC 9110 §12.4.2). A malformed one does not.
func acceptedWeight(parameters string) bool {
	if strings.TrimSpace(parameters) == "" {
		return true
	}
	name, value, ok := strings.Cut(parameters, "=")
	if !ok || !strings.EqualFold(strings.TrimSpace(name), "q") {
		return false
	}
	weight, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	return err == nil && 0 < weight && weight <= 1
}
