//go:build linux && (amd64 || arm64) && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5 && sidecar_alone_days

package sidecare2e

// alone_world_days_test.go -- days that pass on the journeys' server (alone_world_people_test.go's /pass). They pass for the wall
// clock of this program (passeddays), and Redis and the object store are programs of their own, for which none passed:
//
//	Redis         answers its time to a sign-in, which is refused where the two clocks differ. Here it answers with the days that
//	              passed (aloneDaysRedis)
//	object store  refuses a request that was signed at another time than its own. The runner starts it at aloneStoreAddress, and
//	              this program listens where the server looks for it: it takes the server's requests, signs each again at the
//	              store's time and answers with the days that passed, so that nothing there is older than it is for the server
//	              (aloneDaysStore)

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7/pkg/s3utils"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar/sidecartest/passeddays"
)

const (
	// where the server's settings have its object store
	aloneStoreListen = "127.0.0.1:59000"
	// where the runner starts it for a server on which days pass
	aloneStoreAddress = "127.0.0.1:59001"
	aloneStoreUser    = "sidecar-local-test"
	aloneStoreKey     = "sidecar-local-test-only"
)

func init() {
	alonePassDays = func(days int) {
		aloneDaysRedisOnce.Do(aloneDaysRedisStart)
		passeddays.Pass(time.Duration(days) * 24 * time.Hour)
	}
	if os.Getenv(aloneWorldEnv) == "" {
		return
	}
	// before the test environment looks for the store
	listener, err := net.Listen("tcp4", aloneStoreListen)
	if err != nil {
		panic(fmt.Sprintf("the store whose days pass has no address: %v", err))
	}
	go http.Serve(listener, newAloneDaysStore())
}

var aloneDaysRedisOnce sync.Once

// The sign-ins' client of Redis hears the time with the days that passed.
func aloneDaysRedisStart() {
	err := server.RedisAuth(context.Background(), func(_ context.Context, client server.RedisClient) error {
		client.AddHook(aloneDaysRedis{})
		return nil
	})
	if err != nil {
		panic(fmt.Sprintf("no day can pass for the sign-ins: %v", err))
	}
}

type aloneDaysRedis struct{}

func (self aloneDaysRedis) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (self aloneDaysRedis) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, command redis.Cmder) error {
		err := next(ctx, command)
		if told, ok := command.(*redis.TimeCmd); ok && err == nil {
			told.SetVal(told.Val().Add(passeddays.Passed()))
		}
		return err
	}
}

func (self aloneDaysRedis) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

var aloneStoreTimePattern = regexp.MustCompile(`<(LastModified|Initiated)>([^<]+)</`)

// Hands each request of the server's on to the object store, signed at its time. Nobody but the server knows the address.
func newAloneDaysStore() http.Handler {
	return &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			out := request.Out
			out.URL.Scheme, out.URL.Host, out.Host = "http", aloneStoreAddress, request.In.Host
			if strings.HasPrefix(out.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
				size, err := strconv.ParseInt(out.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64)
				if err != nil {
					size = -1
				}
				out.Body = struct {
					io.Reader
					io.Closer
				}{&aloneSignedChunks{from: bufio.NewReader(out.Body)}, out.Body}
				out.ContentLength, out.TransferEncoding = size, nil
				if size == 0 {
					// with a body to read, no length is said
					out.Body = http.NoBody
				}
				out.Header.Del("Content-Encoding")
			}
			aloneSignForStore(out, time.Now().Add(-passeddays.Passed()))
		},
		ModifyResponse: func(answer *http.Response) error {
			passed := passeddays.Passed()
			for _, name := range []string{"Last-Modified", "Date"} {
				if at, err := http.ParseTime(answer.Header.Get(name)); err == nil {
					answer.Header.Set(name, at.Add(passed).UTC().Format(http.TimeFormat))
				}
			}
			if passed == 0 || !strings.Contains(answer.Header.Get("Content-Type"), "xml") {
				return nil
			}
			listed, err := io.ReadAll(answer.Body)
			answer.Body.Close()
			if err != nil {
				return err
			}
			listed = aloneStoreTimePattern.ReplaceAllFunc(listed, func(line []byte) []byte {
				parts := aloneStoreTimePattern.FindSubmatch(line)
				at, err := time.Parse(time.RFC3339, string(parts[2]))
				if err != nil {
					return line
				}
				return fmt.Appendf(nil, "<%s>%s</", parts[1], at.Add(passed).UTC().Format("2006-01-02T15:04:05.000Z"))
			})
			answer.Body, answer.ContentLength = io.NopCloser(bytes.NewReader(listed)), int64(len(listed))
			answer.Header.Set("Content-Length", strconv.Itoa(len(listed)))
			return nil
		},
	}
}

// Signs request as the store's one user at the time at, over all of its own headers and without its body.
func aloneSignForStore(request *http.Request, at time.Time) {
	for _, name := range []string{"Authorization", "X-Amz-Decoded-Content-Length", "X-Amz-Trailer", "X-Forwarded-For"} {
		request.Header.Del(name)
	}
	day, stamp := at.UTC().Format("20060102"), at.UTC().Format("20060102T150405Z")
	const unsigned = "UNSIGNED-PAYLOAD"
	request.Header.Set("X-Amz-Date", stamp)
	request.Header.Set("X-Amz-Content-Sha256", unsigned)
	names, values := []string{"host"}, map[string]string{"host": request.Host}
	for name, value := range request.Header {
		if name = strings.ToLower(name); strings.HasPrefix(name, "x-amz-") {
			names, values[name] = append(names, name), strings.TrimSpace(strings.Join(value, ","))
		}
	}
	slices.Sort(names)
	canonical := &strings.Builder{}
	fmt.Fprintf(canonical, "%s\n%s\n%s\n", request.Method, s3utils.EncodePath(request.URL.Path), aloneStoreQuery(request.URL))
	for _, name := range names {
		fmt.Fprintf(canonical, "%s:%s\n", name, values[name])
	}
	signed := strings.Join(names, ";")
	fmt.Fprintf(canonical, "\n%s\n%s", signed, unsigned)
	digest := sha256.Sum256([]byte(canonical.String()))
	const region = "us-east-1"
	scope := day + "/" + region + "/s3/aws4_request"
	key := []byte("AWS4" + aloneStoreKey)
	for _, part := range []string{day, region, "s3", "aws4_request", "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + hex.EncodeToString(digest[:])} {
		code := hmac.New(sha256.New, key)
		code.Write([]byte(part))
		key = code.Sum(nil)
	}
	request.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%x", aloneStoreUser, scope, signed, key))
}

func aloneStoreQuery(address *url.URL) string {
	return strings.ReplaceAll(address.Query().Encode(), "+", "%20")
}

// The body of a request that was signed chunk by chunk, without the signatures.
type aloneSignedChunks struct {
	from  *bufio.Reader
	left  int64
	ended bool
}

func (self *aloneSignedChunks) Read(into []byte) (int, error) {
	if self.ended {
		return 0, io.EOF
	}
	if self.left == 0 {
		line, err := self.from.ReadString('\n')
		if err != nil {
			return 0, errors.Join(io.ErrUnexpectedEOF, err)
		}
		count, _, _ := strings.Cut(strings.TrimSpace(line), ";")
		if self.left, err = strconv.ParseInt(count, 16, 64); err != nil {
			return 0, err
		}
		if self.left == 0 {
			// what follows signs the whole
			self.ended = true
			if _, err = io.Copy(io.Discard, self.from); err == nil {
				err = io.EOF
			}
			return 0, err
		}
	}
	count, err := self.from.Read(into[:min(int64(len(into)), self.left)])
	if self.left -= int64(count); self.left == 0 && err == nil {
		_, err = self.from.Discard(len("\r\n"))
	}
	return count, err
}
