package controller

// st_archive_fallback.go — historical boundary reads from the Finney archive.
//
// A root's recovery reads its v1 source epoch's boundary blocks
// (st_ledger_v2_recovery.go): the epoch's authenticated window reads their
// headers (PayoutEpochAuthority), and the head flags read bindingAt at them
// (BindingsAt). An endpoint that keeps no history answers that it does not
// hold such a block: on 2026-11-30 lite.chain.opentensor.ai answered "block
// not found" for epoch 3's boundaries, 9,348,028 and 9,398,428, which the
// archive serves. Only then, and only for those reads, the read goes to the
// public Finney archive: the two boundary headers, which it also witnesses,
// or the binding views at the two boundary blocks. It is read-only, sends no
// transaction and reads nothing else, and each use is logged and counted.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"
)

// The public Finney archive's EVM JSON-RPC: a seam the tests replace.
var stArchiveRpcUrl = "https://archive.chain.opentensor.ai"

// Bound of one archive read, which the archive's rate limit can slow.
const stArchiveReadTimeout = 2 * time.Minute

// errStHistoricalBlockMissing: an endpoint answered that it does not hold a
// historical block.
var errStHistoricalBlockMissing = errors.New("st: the endpoint does not hold the block")

var stArchiveReads = prometheus.NewCounter(prometheus.CounterOpts{
	Namespace: "urnetwork", Subsystem: "st", Name: "archive_reads_total",
	Help: "Historical boundary reads (an epoch's boundary headers, or bindingAt at its boundary blocks) that the configured endpoints did not hold and the Finney archive answered.",
})

func init() {
	prometheus.MustRegister(stArchiveReads)
}

// Whether err says an endpoint does not hold a historical block or its
// state, as endpoints without history answer.
func stIsHistoricalChainReadMissing(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errStHistoricalBlockMissing) {
		return true
	}
	message := strings.ToLower(err.Error())
	// "block 0x8ea3bc not found", "header not found"
	if strings.Contains(message, "not found") && (strings.Contains(message, "block") || strings.Contains(message, "header")) {
		return true
	}
	for _, fragment := range []string{"unknown block", "discarded", "pruned", "missing trie node", "state not available", "state unavailable"} {
		if strings.Contains(message, fragment) {
			return true
		}
	}
	return false
}

// stReadBoundaryHeaders reads the raw headers of blocks in one batch. An
// endpoint answering null, or that it does not hold a block, does not hold
// it (errStHistoricalBlockMissing).
func stReadBoundaryHeaders(ctx context.Context, client *ethclient.Client, blocks []uint64) ([]json.RawMessage, error) {
	headers := make([]json.RawMessage, len(blocks))
	batch := make([]rpc.BatchElem, len(blocks))
	for index, block := range blocks {
		batch[index] = rpc.BatchElem{Method: "eth_getBlockByNumber", Args: []any{hexutil.EncodeUint64(block), false}, Result: &headers[index]}
	}
	if err := client.Client().BatchCallContext(ctx, batch); err != nil {
		return nil, err
	}
	for index, block := range blocks {
		if err := batch[index].Error; err != nil {
			if stIsHistoricalChainReadMissing(err) {
				return nil, fmt.Errorf("%w: block %d: %v", errStHistoricalBlockMissing, block, err)
			}
			return nil, errors.Join(fmt.Errorf("st: header of block %d unavailable", block), err)
		}
		if len(headers[index]) == 0 || string(headers[index]) == "null" {
			return nil, fmt.Errorf("%w: block %d", errStHistoricalBlockMissing, block)
		}
	}
	return headers, nil
}

// stDialArchive connects to the Finney archive.
func stDialArchive(ctx context.Context) (*ethclient.Client, error) {
	client, err := ethclient.DialContext(ctx, stArchiveRpcUrl)
	if err != nil {
		return nil, fmt.Errorf("st: the Finney archive: %w", err)
	}
	return client, nil
}

// stReadFromArchive runs one read against the Finney archive, bounded.
func stReadFromArchive(ctx context.Context, read func(context.Context, *ethclient.Client) error) error {
	ctx, cancel := context.WithTimeout(ctx, stArchiveReadTimeout)
	defer cancel()
	client, err := stDialArchive(ctx)
	if err != nil {
		return err
	}
	defer client.Close()
	if err := read(ctx, client); err != nil {
		return fmt.Errorf("st: the Finney archive: %w", err)
	}
	return nil
}

// stLogArchiveRead logs and counts a read the archive answered.
func stLogArchiveRead(format string, args ...any) {
	stArchiveReads.Inc()
	glog.Warningf("[st]%s read from the Finney archive: the configured endpoints do not hold them\n", fmt.Sprintf(format, args...))
}
