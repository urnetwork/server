package controller

// st_archive_fallback_test.go — a historical boundary read that the
// configured endpoints do not hold is answered by the Finney archive, and
// nothing else is sent there (st_archive_fallback.go).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
)

// Controller tests never reach the public Finney archive: a fallback read
// fails at once unless a test points it at a server of its own.
func init() {
	stArchiveRpcUrl = "http://127.0.0.1:1"
}

// A JSON-RPC endpoint in front of handler that records each method it is sent.
type stRecordingRpcEndpoint struct {
	stateLock sync.Mutex
	methods   []string
	server    *httptest.Server
}

func newStRecordingRpcEndpoint(t testing.TB, handler http.Handler) *stRecordingRpcEndpoint {
	t.Helper()
	endpoint := &stRecordingRpcEndpoint{}
	endpoint.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var calls []struct {
			Method string `json:"method"`
		}
		if bytes.HasPrefix(bytes.TrimSpace(body), []byte("[")) {
			_ = json.Unmarshal(body, &calls)
		} else {
			calls = make([]struct {
				Method string `json:"method"`
			}, 1)
			_ = json.Unmarshal(body, &calls[0])
		}
		endpoint.stateLock.Lock()
		for _, call := range calls {
			endpoint.methods = append(endpoint.methods, call.Method)
		}
		endpoint.stateLock.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(endpoint.server.Close)
	return endpoint
}

func (self *stRecordingRpcEndpoint) sent() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.methods)
}

// Points the archive fallback at url for the test's life.
func withStArchiveRpcUrl(t testing.TB, url string) {
	t.Helper()
	previous := stArchiveRpcUrl
	stArchiveRpcUrl = url
	t.Cleanup(func() { stArchiveRpcUrl = previous })
}

// Headers as an endpoint without history answers them, and as one with it.
type stBoundaryHeadersRpc struct {
	held bool
}

func (self *stBoundaryHeadersRpc) GetBlockByNumber(ctx context.Context, tag rpc.BlockNumber, full bool) (map[string]any, error) {
	if !self.held {
		return nil, nil
	}
	return map[string]any{"number": hexutil.EncodeUint64(uint64(tag)), "hash": "0x" + string(bytes.Repeat([]byte("ab"), 32)), "timestamp": "0x1"}, nil
}

func stBoundaryHeadersEndpoint(t testing.TB, held bool) *stRecordingRpcEndpoint {
	t.Helper()
	server := rpc.NewServer()
	if err := server.RegisterName("eth", &stBoundaryHeadersRpc{held: held}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	return newStRecordingRpcEndpoint(t, server)
}

// What endpoints without history answer counts as missing; a rate limit, a
// timeout or an unknown method does not, and is retried as before.
func TestStHistoricalChainReadMissingClassifiesAnswers(t *testing.T) {
	for _, message := range []string{"block 0x8ea3bc not found", "header not found", "Unknown block", "State already discarded for BlockId::Hash(0x01)", "missing trie node 0x01", "state at block 9348028 is pruned", "state not available", "historical state unavailable"} {
		if !stIsHistoricalChainReadMissing(errors.New(message)) {
			t.Fatalf("%q is not read as a missing block", message)
		}
	}
	for _, message := range []string{"429 Too Many Requests", "context deadline exceeded", "the method eth_foo does not exist/is not available", "connection refused"} {
		if stIsHistoricalChainReadMissing(errors.New(message)) {
			t.Fatalf("%q is read as a missing block", message)
		}
	}
	if stIsHistoricalChainReadMissing(nil) || !stIsHistoricalChainReadMissing(errStHistoricalBlockMissing) {
		t.Fatal("nil or the sentinel misread")
	}
}

// An endpoint answering null for a historical header does not hold it; the
// archive, asked for those headers alone, answers them.
func TestStBoundaryHeadersComeFromTheArchiveWhenTheEndpointLacksThem(t *testing.T) {
	ctx := t.Context()
	configured := stBoundaryHeadersEndpoint(t, false)
	archive := stBoundaryHeadersEndpoint(t, true)
	client, err := ethclient.DialContext(ctx, configured.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	blocks := []uint64{9_348_028, 9_398_428}
	if _, err := stReadBoundaryHeaders(ctx, client, blocks); !errors.Is(err, errStHistoricalBlockMissing) {
		t.Fatalf("a null header read as %v", err)
	}
	withStArchiveRpcUrl(t, archive.server.URL)
	var headers []json.RawMessage
	if err := stReadFromArchive(ctx, func(ctx context.Context, archiveClient *ethclient.Client) error {
		headers, err = stReadBoundaryHeaders(ctx, archiveClient, blocks)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(headers) != 2 || !bytes.Contains(headers[0], []byte(`"0x8ea3bc"`)) || !bytes.Contains(headers[1], []byte(`"0x8f689c"`)) {
		t.Fatalf("archive headers %s", headers)
	}
	if sent := archive.sent(); !slices.Equal(sent, []string{"eth_getBlockByNumber", "eth_getBlockByNumber"}) {
		t.Fatalf("the archive was sent %v", sent)
	}
	// an unreachable archive fails the read; it is not answered
	withStArchiveRpcUrl(t, "http://127.0.0.1:1")
	if err := stReadFromArchive(ctx, func(ctx context.Context, archiveClient *ethclient.Client) error {
		_, err := stReadBoundaryHeaders(ctx, archiveClient, blocks)
		return err
	}); err == nil {
		t.Fatal("an unreachable archive answered")
	}
}

// The payout epoch authority of an epoch whose boundary headers the
// configured endpoint does not hold (it answers null for epoch 0's start,
// block 100) reads those two headers from the archive, which witnesses them,
// and is the same authority. The archive is sent header reads and the
// witness's chain identity reads only, and the read is counted. With no
// archive the authority fails, as before.
func TestStPayoutEpochAuthorityReadsMissingHeadersFromTheArchive(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		fixture, _, cfg, restart := newStPayoutPolicyFixture(tb, 2)
		stRetainPolicyPayout(tb, cfg)
		client := restart()
		fixture.configure(225, "")
		want, err := client.PayoutEpochAuthority(tb.Context(), 0)
		if err != nil {
			tb.Fatal(err)
		}

		fixture.configure(225, "missing-window")
		if _, err := client.PayoutEpochAuthority(tb.Context(), 0); err == nil {
			tb.Fatal("an authority without its start header and without an archive was admitted")
		}
		archiveFixture := &stPayoutPolicyRpcFixture{base: fixture.base, head: 225}
		archiveServer := rpc.NewServer()
		if err := errors.Join(archiveServer.RegisterName("eth", archiveFixture), archiveServer.RegisterName("chain", archiveFixture)); err != nil {
			tb.Fatal(err)
		}
		tb.Cleanup(archiveServer.Stop)
		archive := newStRecordingRpcEndpoint(tb, archiveServer)
		withStArchiveRpcUrl(tb, archive.server.URL)
		before := testutil.ToFloat64(stArchiveReads)
		got, err := client.PayoutEpochAuthority(tb.Context(), 0)
		if err != nil {
			tb.Fatal(err)
		}
		if got.Start != want.Start || got.End != want.End || !got.StartTime.Equal(want.StartTime) || !got.EndTime.Equal(want.EndTime) || got.PolicyHash != want.PolicyHash {
			tb.Fatalf("the archive's authority %+v, want %+v", got, want)
		}
		for _, method := range archive.sent() {
			if !slices.Contains([]string{"eth_getBlockByNumber", "eth_chainId", "chain_getBlockHash"}, method) {
				tb.Fatalf("the archive was sent %s (all %v)", method, archive.sent())
			}
		}
		if after := testutil.ToFloat64(stArchiveReads); after != before+1 {
			tb.Fatalf("archive reads counted %v, want %v", after, before+1)
		}
	})
}
