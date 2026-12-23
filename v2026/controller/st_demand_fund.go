package controller

// The operator's make-good commands, bringyourctl st demand-fund and st
// demand-transfer-stake. The first buys alpha for the alpha wallet with the deposit
// path's own funder; the second moves stake the wallet holds to settlement vault2's
// own coldkey. Neither stages into the coordinator nor calls its deposit, and both
// send only through the durable sender the deposit key's other transactions use, so
// they run only where that key is.

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/urfoundation/sn/v2026/demand"
	"github.com/urfoundation/sn/v2026/ss58"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const (
	// stDemandFundDeadline bounds one demand-fund run. One Ensure works for up to 12
	// minutes, and the run calls it again while a conversion is under way, as the
	// deposit task's attempts do.
	stDemandFundDeadline = 60 * time.Minute
	// stDemandFundRetryDelay spaces those calls, as stDepositSoonDelay spaces the
	// deposit task's attempts.
	stDemandFundRetryDelay = stDepositSoonDelay
	// stDemandTransferOperationPrefix names the transfer's durable operation. The rest
	// is the hash of its calldata, so the operation is its exact bytes: run again with
	// the same amount it is the same operation, which the durable sender never sends
	// twice, and another amount is another operation.
	stDemandTransferOperationPrefix = "demand:transfer-stake:"
)

// errStDemandFundUnfunded is a run that ended before the wallet held its target.
// Nothing it started is lost: the funder's journal resumes it on the next run.
var errStDemandFundUnfunded = errors.New("st: the alpha wallet does not hold the target yet; it is safe to run demand-fund again, which resumes what is under way")

// stDemandCore is the configured chain client, whose durable sender the commands use.
func stDemandCore() (*CoreStClient, error) {
	_, client, err := stRequire()
	if err != nil {
		return nil, err
	}
	core, ok := client.(*CoreStClient)
	if !ok {
		return nil, errors.New("st: the demand commands need the chain client")
	}
	return core, nil
}

// stDemandScrubbed is err with no endpoint in its text, for the operator's terminal.
func stDemandScrubbed(err error) error {
	if err == nil {
		return nil
	}
	if scrubbed := stScrubEndpoints(err.Error()); scrubbed != err.Error() {
		return errors.New(scrubbed)
	}
	return err
}

// stDemandAlphaAmount admits an amount of alpha named by the operator: positive, and
// within the 64 bits every alpha amount of the funder and the precompile fits.
func stDemandAlphaAmount(alphaRao *big.Int) error {
	if alphaRao == nil || alphaRao.Sign() <= 0 || !alphaRao.IsUint64() {
		return errors.New("st: --alpha_rao must be a positive whole number of rao below 2^64")
	}
	return nil
}

func stDemandMicroText(micro uint64) string {
	return fmt.Sprintf("%d.%06d", micro/1_000_000, micro%1_000_000)
}

func stDemandSs58(key [32]byte) string {
	address, err := ss58.Encode(key, ss58.BittensorPrefix)
	if err != nil {
		return "?"
	}
	return address
}

// stDemandSleep waits d, or until ctx ends.
func stDemandSleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// stDemandFunding is the funder as demand-fund uses it. *demand.Funder is it.
type stDemandFunding interface {
	stDemandPayer
	Status(ctx context.Context) (*demand.WalletStatus, error)
}

// stDemandFundRun is one demand-fund run, apart from the client it reads with.
type stDemandFundRun struct {
	funding stDemandFunding
	// epoch is the coordinator's current epoch at the finalized head, the epoch whose
	// USDC budget a conversion spends.
	epoch func(context.Context) (uint64, error)
	// hold is the sweep's hold on a conversion (demandSweepHold).
	hold func(context.Context) (string, error)
	// budgetMicro is conversion.max_usdc_per_epoch, for the plan.
	budgetMicro uint64
	now         func() time.Time
	sleep       func(context.Context, time.Duration) error
	out         io.Writer
}

// demandFundRun runs funding, the deposit path's funder, as demand-fund does.
func (self *CoreStClient) demandFundRun(funding stDemandFunding, out io.Writer) *stDemandFundRun {
	hold := self.demandSweepHold
	if self.demandHold != nil {
		hold = self.demandHold
	}
	var budgetMicro uint64
	if wallets, err := stDemandConfig(); err == nil && wallets != nil {
		budgetMicro = wallets.Conversion.MaxUSDCMicroPerEpoch
	}
	return &stDemandFundRun{funding: funding, epoch: self.PendingEpoch, hold: hold, budgetMicro: budgetMicro, now: server.NowUtc, sleep: stDemandSleep, out: out}
}

// StDemandFund makes the alpha wallet hold at least alphaRao of alpha on its deposit
// hotkey with the funder the deposit path uses, exactly as fundDemandDeposit asks it:
// Ensure for the coordinator's current epoch, so its conversion route, the epoch's
// USDC budget, the price guard, its settle-first steps, its alerts and its state all
// apply. It never stages and never deposits. A dry run prints the plan from the
// funder's Status and sends and converts nothing.
func StDemandFund(ctx context.Context, alphaRao *big.Int, dryRun bool, out io.Writer) error {
	if err := stDemandAlphaAmount(alphaRao); err != nil {
		return err
	}
	core, err := stDemandCore()
	if err != nil {
		return err
	}
	funder, err := core.demandFunder()
	if err != nil {
		return stDemandScrubbed(err)
	}
	if funder == nil {
		return fmt.Errorf("st: the vault has no %s", demand.ResourceName)
	}
	run := core.demandFundRun(funder, out)
	if dryRun {
		return stDemandScrubbed(run.plan(ctx, alphaRao))
	}
	return stDemandScrubbed(run.fund(ctx, alphaRao, stDemandFundDeadline))
}

func (self *stDemandFundRun) say(format string, args ...any) {
	fmt.Fprintf(self.out, "%s demand-fund: %s\n", self.now().UTC().Format(time.RFC3339), stScrubEndpoints(fmt.Sprintf(format, args...)))
}

// fund runs Ensure until the wallet holds need, a step refuses, or budget has passed.
// A refusal, the epoch's USDC budget and the price guard among them, ends the run with
// the funder's own error. What is still under way waits and runs Ensure again.
func (self *stDemandFundRun) fund(ctx context.Context, need *big.Int, budget time.Duration) error {
	if err := stDemandAlphaAmount(need); err != nil {
		return err
	}
	deadline := self.now().Add(budget)
	self.say("the alpha wallet is to hold at least %s rao on its deposit hotkey; trying until %s", need, deadline.UTC().Format(time.RFC3339))
	last := "nothing yet"
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !self.now().Before(deadline) {
			return fmt.Errorf("%w (last: %s)", errStDemandFundUnfunded, stScrubEndpoints(last))
		}
		epoch, err := self.epoch(ctx)
		if err != nil {
			// A read that fails refuses nothing.
			last = fmt.Sprintf("the coordinator's current epoch: %s", err)
			self.say("%s; trying again", last)
		} else if hold, err := self.hold(ctx); err != nil || hold != "" {
			if err != nil {
				hold = err.Error()
			}
			last = fmt.Sprintf("epoch %d: no conversion now: %s", epoch, hold)
			self.say("%s; trying again", last)
		} else {
			// The send context is the run's own, without its deadline, as in
			// fundDemandDeposit: a send's database work must outlive the run.
			ensureCtx, cancel := context.WithDeadline(context.WithValue(ctx, stDemandSendContextKey{}, ctx), deadline)
			result, err := self.funding.Ensure(ensureCtx, demand.Request{Epoch: epoch, NeedRao: new(big.Int).Set(need)})
			cancel()
			switch {
			case err == nil && result != nil && result.Funded:
				self.say("epoch %d: funded: the alpha wallet holds %s rao on its deposit hotkey (target %s rao)", epoch, stDemandAlphaText(result.AlphaRao), need)
				return nil
			case err == nil && result != nil:
				last = fmt.Sprintf("epoch %d: the alpha wallet holds %s of %s rao; waiting on %s", epoch, stDemandAlphaText(result.AlphaRao), need, result.Waiting)
				self.say("%s", last)
			case err == nil:
				return errors.New("st: the funder returned no result")
			case errors.Is(err, demand.ErrStale) || stDemandStillUnderWay(err):
				last = fmt.Sprintf("epoch %d: still under way: %s", epoch, err)
				self.say("%s", last)
			default:
				return fmt.Errorf("st: demand-fund epoch %d: %w", epoch, err)
			}
		}
		delay := min(stDemandFundRetryDelay, deadline.Sub(self.now()))
		if 0 < delay {
			if err := self.sleep(ctx, delay); err != nil {
				return err
			}
		}
	}
}

func stDemandAlphaText(rao *big.Int) string {
	if rao == nil {
		return "?"
	}
	return rao.String()
}

// plan prints what a run would ask of the funder, from its Status. It sends nothing
// and converts nothing.
func (self *stDemandFundRun) plan(ctx context.Context, need *big.Int) error {
	if err := stDemandAlphaAmount(need); err != nil {
		return err
	}
	epoch, err := self.epoch(ctx)
	if err != nil {
		return fmt.Errorf("st: the coordinator's current epoch: %w", err)
	}
	status, err := self.funding.Status(ctx)
	if err != nil {
		return err
	}
	alpha, ok := new(big.Int).SetString(status.AlphaRao, 10)
	if !ok {
		return fmt.Errorf("st: the funder reports alpha %q", status.AlphaRao)
	}
	shortfall := new(big.Int).Sub(need, alpha)
	if shortfall.Sign() < 0 {
		shortfall.SetInt64(0)
	}
	out := self.out
	fmt.Fprintf(out, "demand-fund plan (dry run: nothing is sent and nothing converts)\n")
	fmt.Fprintf(out, "  epoch:              %d, the coordinator's current epoch; a conversion spends its USDC budget\n", epoch)
	fmt.Fprintf(out, "  alpha wallet:       %s\n", status.AlphaAddress)
	fmt.Fprintf(out, "  deposit hotkey:     0x%s\n", status.Hotkey)
	fmt.Fprintf(out, "  alpha on hotkey:    %s rao\n", status.AlphaRao)
	fmt.Fprintf(out, "  target:             %s rao, what the wallet is to hold at least\n", need)
	fmt.Fprintf(out, "  shortfall:          %s rao, what a run would convert USDC for\n", shortfall)
	fmt.Fprintf(out, "  TAO for gas:        %d rao (reserve %d rao)\n", status.NativeRao, status.GasReserveRao)
	fmt.Fprintf(out, "  wTAO:               %s wei\n", status.WTAOWei)
	fmt.Fprintf(out, "  USDC wallet:        %s\n", status.USDCAddress)
	fmt.Fprintf(out, "  USDC:               %s\n", stDemandMicroText(status.USDCMicro))
	fmt.Fprintf(out, "  SOL:                %d lamports\n", status.Lamports)
	fmt.Fprintf(out, "  TAO on Solana:      %d rao\n", status.TaoRao)
	fmt.Fprintf(out, "  conversion enabled: %t\n", status.ConversionEnabled)
	state := status.State
	if state == nil {
		state = &demand.State{}
	}
	switch {
	case epoch < state.Epoch:
		fmt.Fprintf(out, "  USDC budget:        moved on to epoch %d; a conversion for epoch %d is refused\n", state.Epoch, epoch)
	case epoch == state.Epoch:
		left := uint64(0)
		if state.SpentUSDCMicro < self.budgetMicro {
			left = self.budgetMicro - state.SpentUSDCMicro
		}
		fmt.Fprintf(out, "  USDC budget:        %s per epoch; %s spent in epoch %d, %s left\n", stDemandMicroText(self.budgetMicro), stDemandMicroText(state.SpentUSDCMicro), epoch, stDemandMicroText(left))
	default:
		fmt.Fprintf(out, "  USDC budget:        %s per epoch, all of it for epoch %d (epoch %d spent %s)\n", stDemandMicroText(self.budgetMicro), epoch, state.Epoch, stDemandMicroText(state.SpentUSDCMicro))
	}
	underWay := "nothing"
	switch {
	case state.Bridge != nil:
		underWay = fmt.Sprintf("a bridge send of %d rao, signed %s; a run finishes it first", state.Bridge.AmountRao, state.Bridge.SignedAt.UTC().Format(time.RFC3339))
	case state.Swap != nil:
		underWay = fmt.Sprintf("a swap of %s USDC, signed %s; a run finishes it first", stDemandMicroText(state.Swap.AmountMicro), state.Swap.SignedAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(out, "  under way:          %s\n", underWay)
	if status.HotkeyError != "" {
		fmt.Fprintf(out, "  hotkey:             cannot take stake: %s\n", stScrubEndpoints(status.HotkeyError))
	}
	if hold, err := self.hold(ctx); err != nil {
		fmt.Fprintf(out, "  sweep hold:         unknown: %s\n", stScrubEndpoints(err.Error()))
	} else if hold != "" {
		fmt.Fprintf(out, "  sweep hold:         %s\n", hold)
	}
	verdict := "a run converts USDC for the shortfall, within the epoch's budget, the price guard and the funder's other limits"
	switch {
	case shortfall.Sign() == 0:
		verdict = "a run converts nothing: the wallet already holds the target"
	case !status.ConversionEnabled:
		verdict = "a run refuses: USDC conversion is disabled in demand.yml"
	case epoch < state.Epoch:
		verdict = "a run refuses: the funder's budget has moved on to a later epoch"
	case status.HotkeyError != "":
		verdict = "a run refuses: the deposit hotkey cannot take stake"
	}
	fmt.Fprintf(out, "  a run:              %s\n", verdict)
	return nil
}

// stDemandTransferOperation is the durable operation of a transfer with calldata.
func stDemandTransferOperation(calldata []byte) string {
	return stDemandTransferOperationPrefix + hex.EncodeToString(crypto.Keccak256(calldata))
}

// stDemandTransferColdkey is the one coldkey the deposit key may transfer its stake
// to: vault2's own, the mirror of vault2's address, which vault2's selfColdkey() must
// read back before anything is sent.
func stDemandTransferColdkey(cfg *StConfig) ([32]byte, bool) {
	if cfg == nil || cfg.VaultV2 == (common.Address{}) {
		return [32]byte{}, false
	}
	return ss58.EvmMirrorPubkey(cfg.VaultV2), true
}

// demandTransferIntent reports whether intent is the transfer demand-transfer-stake
// sends from the alpha wallet: its stake on the deposit hotkey, on this subnet, to
// vault2's own coldkey and to no other, a positive amount, under the operation its
// bytes name. As for the conversion's calls, demand.yml gates only a new intent; a
// retained one already holds a nonce of the deposit key, so its form admits it.
func (self *CoreStClient) demandTransferIntent(intent *model.StTransactionIntent) bool {
	if intent == nil || self.cfg == nil || self.cfg.DepositKey == nil || self.cfg.Netuid == 0 || self.cfg.Netuid > 65535 {
		return false
	}
	destination, ok := stDemandTransferColdkey(self.cfg)
	if !ok || !strings.EqualFold(intent.ToAddress, stStakingPrecompileAddress.Hex()) || len(intent.Calldata) != 164 {
		return false
	}
	if intent.IntentId == (server.Id{}) {
		wallets, err := stDemandConfig()
		if err != nil || wallets == nil || stDemandBinding(self.cfg, wallets) != nil {
			return false
		}
	}
	amount := new(big.Int).SetBytes(intent.Calldata[132:164])
	if amount.Sign() <= 0 || !amount.IsUint64() {
		return false
	}
	canonical, err := stPackTransferStake(destination, self.cfg.DepositHotkey, self.cfg.Netuid, amount)
	if err != nil || !bytes.Equal(canonical, intent.Calldata) {
		return false
	}
	logicalKey, err := stTransactionLogicalKey(self.cfg, stDemandTransferOperation(intent.Calldata))
	return err == nil && intent.LogicalKey == logicalKey &&
		strings.EqualFold(intent.FromAddress, crypto.PubkeyToAddress(self.cfg.DepositKey.PublicKey).Hex()) &&
		strings.EqualFold(intent.CalldataHash, crypto.Keccak256Hash(intent.Calldata).Hex()) &&
		intent.DeploymentKey == self.cfg.DeploymentKey() && intent.ChainId == self.cfg.ChainId &&
		strings.EqualFold(intent.GenesisHash, hexutil.Encode(self.cfg.GenesisHash[:])) &&
		intent.Profile == self.cfg.Profile && intent.DeploymentId == self.cfg.DeploymentId
}

// stDemandTransfer is one demand-transfer-stake run, apart from the client it reads
// and sends with.
type stDemandTransfer struct {
	cfg     *StConfig
	wallets *demand.Config
	// evm reads as the alpha wallet at the latest block, as the funder does.
	evm demand.EVM
	// vault2Coldkey is vault2's selfColdkey() at the finalized head.
	vault2Coldkey func(context.Context) ([32]byte, error)
	// sender is the durable sender of the alpha wallet, the deposit key.
	sender demand.Sender
	// prior is the latest intent of a logical operation, nil when it has none.
	prior func(context.Context, string) (*model.StTransactionIntent, error)
	out   io.Writer
}

// demandTransfer is demand-transfer-stake on this client: demand.yml's alpha wallet,
// which must be the deposit signer on the deposit hotkey, and the durable sender.
func (self *CoreStClient) demandTransfer(out io.Writer) (*stDemandTransfer, error) {
	wallets, err := stDemandConfig()
	if err != nil {
		return nil, err
	}
	if wallets == nil {
		return nil, fmt.Errorf("st: the vault has no %s", demand.ResourceName)
	}
	if err := stDemandBinding(self.cfg, wallets); err != nil {
		return nil, err
	}
	return &stDemandTransfer{
		cfg:     self.cfg,
		wallets: wallets,
		evm:     &stDemandEvm{core: self, from: wallets.AlphaAddress},
		vault2Coldkey: func(ctx context.Context) ([32]byte, error) {
			return stViewAt(self, ctx, self.cfg.VaultV2, stLedgerV2VaultAbi.PackSelfColdkey(), stLedgerV2VaultAbi.UnpackSelfColdkey)
		},
		sender: &stDemandSender{core: self, key: wallets.AlphaKey()},
		prior:  stDemandPriorIntent,
		out:    out,
	}, nil
}

// stDemandPriorIntent reads an operation's latest intent; a database that fails is an
// error, not a panic.
func stDemandPriorIntent(ctx context.Context, logicalKey string) (intent *model.StTransactionIntent, err error) {
	defer func() {
		if r := recover(); r != nil {
			intent, err = nil, fmt.Errorf("st: transaction intent read: %v", r)
		}
	}()
	return model.GetStTransactionIntent(ctx, logicalKey), nil
}

// StDemandTransferStake transfers exactly alphaRao of the alpha wallet's stake on its
// deposit hotkey to settlement vault2's coldkey, on the same hotkey and subnet,
// through the durable sender the funder's stake uses. The destination is read from
// chain, never named. A dry run prints the plan and sends nothing.
func StDemandTransferStake(ctx context.Context, alphaRao *big.Int, dryRun bool, out io.Writer) error {
	if err := stDemandAlphaAmount(alphaRao); err != nil {
		return err
	}
	core, err := stDemandCore()
	if err != nil {
		return err
	}
	transfer, err := core.demandTransfer(out)
	if err != nil {
		return stDemandScrubbed(err)
	}
	return stDemandScrubbed(transfer.run(ctx, alphaRao, dryRun))
}

// stDemandTransferPlan is what a transfer would send, and what it was checked against.
type stDemandTransferPlan struct {
	amount           *big.Int
	mirror           [32]byte
	destination      [32]byte
	stake            *big.Int
	destinationStake *big.Int
	calldata         []byte
	operation        string
	logicalKey       string
	// prior is this exact transfer's earlier intent, if it has one.
	prior *model.StTransactionIntent
	// simulated is what the eth_call of the transfer returned; nil when it was not made.
	simulated []byte
}

// sent reports a prior intent that has already moved the stake.
func (self *stDemandTransferPlan) sent() bool {
	return self.prior != nil && self.prior.Status == model.StTxFinalized
}

func (self *stDemandTransfer) stakeOf(ctx context.Context, coldkey [32]byte) (*big.Int, error) {
	data, err := stPackGetStake(self.cfg.DepositHotkey, coldkey, self.cfg.Netuid)
	if err != nil {
		return nil, err
	}
	raw, err := self.evm.Call(ctx, stStakingPrecompileAddress, data)
	if err != nil {
		return nil, fmt.Errorf("st: read the stake of coldkey 0x%x: %w", coldkey, err)
	}
	if len(raw) != 32 {
		return nil, fmt.Errorf("st: getStake returned %d bytes, want 32", len(raw))
	}
	return new(big.Int).SetBytes(raw), nil
}

// check plans the transfer of amount, and refuses it unless it can go out as planned.
// An earlier intent of this exact transfer is the transfer itself: one sent or still
// under way is not checked again, since the durable sender finishes it and never sends
// it twice; one that ended without moving stake is refused.
func (self *stDemandTransfer) check(ctx context.Context, amount *big.Int) (*stDemandTransferPlan, error) {
	if err := stDemandAlphaAmount(amount); err != nil {
		return nil, err
	}
	cfg := self.cfg
	if cfg == nil || cfg.Netuid == 0 || cfg.Netuid > 65535 {
		return nil, errors.New("st: the transfer needs st.yml's netuid")
	}
	if err := stDemandBinding(cfg, self.wallets); err != nil {
		return nil, err
	}
	expected, ok := stDemandTransferColdkey(cfg)
	if !ok {
		return nil, errors.New("st: settlement vault2 is not configured (st.yml vault_v2_address); nothing is sent")
	}
	destination, err := self.vault2Coldkey(ctx)
	if err != nil {
		return nil, fmt.Errorf("st: read vault2's selfColdkey(): %w", err)
	}
	if destination != expected {
		return nil, fmt.Errorf("st: vault2 %s reads selfColdkey() 0x%x, not its own mirror 0x%x; nothing is sent", cfg.VaultV2.Hex(), destination, expected)
	}
	plan := &stDemandTransferPlan{amount: new(big.Int).Set(amount), mirror: ss58.EvmMirrorPubkey(self.wallets.AlphaAddress), destination: destination}
	if plan.destination == plan.mirror {
		return nil, errors.New("st: vault2's coldkey is the alpha wallet's own; nothing is sent")
	}
	if plan.calldata, err = stPackTransferStake(destination, cfg.DepositHotkey, cfg.Netuid, amount); err != nil {
		return nil, err
	}
	plan.operation = stDemandTransferOperation(plan.calldata)
	if plan.logicalKey, err = stTransactionLogicalKey(cfg, plan.operation); err != nil {
		return nil, err
	}
	if plan.prior, err = self.prior(ctx, plan.logicalKey); err != nil {
		return nil, err
	}
	if plan.stake, err = self.stakeOf(ctx, plan.mirror); err != nil {
		return nil, err
	}
	if plan.destinationStake, err = self.stakeOf(ctx, destination); err != nil {
		return nil, err
	}
	if plan.prior != nil {
		switch plan.prior.Status {
		case model.StTxReverted:
			// A revert moved nothing, and the operation may be sent again.
		case model.StTxCanceled, model.StTxSuperseded, model.StTxFailed, model.StTxInvalid:
			return nil, fmt.Errorf("st: an earlier transfer of exactly %s rao ended %s and is not sent again; name another amount", amount, plan.prior.Status)
		default:
			return plan, nil
		}
	}
	if plan.stake.Cmp(amount) < 0 {
		return nil, fmt.Errorf("st: the alpha wallet holds %s rao on its deposit hotkey, below the %s rao to transfer; nothing is sent", plan.stake, amount)
	}
	simulated, err := self.evm.Call(ctx, stStakingPrecompileAddress, plan.calldata)
	if err != nil {
		return nil, fmt.Errorf("st: the transfer's eth_call from the alpha wallet fails: %w; nothing is sent", err)
	}
	plan.simulated = append([]byte{}, simulated...)
	return plan, nil
}

func (self *stDemandTransfer) print(plan *stDemandTransferPlan, dryRun bool) {
	out := self.out
	if dryRun {
		fmt.Fprintf(out, "demand-transfer-stake plan (dry run: nothing is sent)\n")
	} else {
		fmt.Fprintf(out, "demand-transfer-stake plan\n")
	}
	fmt.Fprintf(out, "  alpha wallet:        %s\n", self.wallets.AlphaAddress.Hex())
	fmt.Fprintf(out, "  its mirror coldkey:  0x%x (%s)\n", plan.mirror, stDemandSs58(plan.mirror))
	fmt.Fprintf(out, "  deposit hotkey:      0x%x (%s)\n", self.cfg.DepositHotkey, stDemandSs58(self.cfg.DepositHotkey))
	fmt.Fprintf(out, "  subnet:              %d to %d\n", self.cfg.Netuid, self.cfg.Netuid)
	fmt.Fprintf(out, "  vault2:              %s\n", self.cfg.VaultV2.Hex())
	fmt.Fprintf(out, "  destination coldkey: 0x%x (%s), vault2's selfColdkey()\n", plan.destination, stDemandSs58(plan.destination))
	fmt.Fprintf(out, "  amount:              %s rao\n", plan.amount)
	fmt.Fprintf(out, "  wallet's stake:      %s rao on the hotkey\n", plan.stake)
	fmt.Fprintf(out, "  vault2's stake:      %s rao on the hotkey\n", plan.destinationStake)
	fmt.Fprintf(out, "  operation:           %s\n", plan.operation)
	fmt.Fprintf(out, "  calldata:            %s\n", hexutil.Encode(plan.calldata))
	switch {
	case plan.sent():
		fmt.Fprintf(out, "  earlier transfer:    this exact transfer was sent in tx %s; a run sends nothing\n", stDemandTxText(plan.prior))
	case plan.prior != nil && plan.prior.Status != model.StTxReverted:
		fmt.Fprintf(out, "  earlier transfer:    this exact transfer is under way (%s, tx %s); a run finishes it and sends nothing new\n", plan.prior.Status, stDemandTxText(plan.prior))
	case plan.prior != nil:
		fmt.Fprintf(out, "  earlier transfer:    reverted in tx %s, which moved nothing\n", stDemandTxText(plan.prior))
	}
	if plan.simulated != nil {
		fmt.Fprintf(out, "  eth_call from wallet: succeeds (returned %s)\n", hexutil.Encode(plan.simulated))
	}
}

func stDemandTxText(intent *model.StTransactionIntent) string {
	if intent == nil || intent.CurrentTxHash == nil {
		return "(none yet)"
	}
	return *intent.CurrentTxHash
}

// run plans the transfer, prints the plan, and unless dryRun sends it. The durable
// sender settles the wallet's earlier transactions first; the transfer is planned and
// checked again after that, and only what that check admits is sent.
func (self *stDemandTransfer) run(ctx context.Context, amount *big.Int, dryRun bool) error {
	plan, err := self.check(ctx, amount)
	if err != nil {
		return err
	}
	self.print(plan, dryRun)
	if dryRun {
		return nil
	}
	if plan.sent() {
		fmt.Fprintf(self.out, "already sent: tx %s\n", stDemandTxText(plan.prior))
		return nil
	}
	hash, err := self.sender.SendPrepared(ctx, func(ctx context.Context) (string, common.Address, []byte, error) {
		again, err := self.check(ctx, amount)
		if err != nil {
			return "", common.Address{}, nil, err
		}
		if again.operation != plan.operation {
			return "", common.Address{}, nil, errors.New("st: the transfer changed since it was planned; nothing is sent")
		}
		return again.operation, stStakingPrecompileAddress, again.calldata, nil
	})
	if err != nil {
		return fmt.Errorf("st: transfer stake: %w", err)
	}
	if hash == "" {
		return errors.New("st: transfer stake: the durable sender sent nothing")
	}
	fmt.Fprintf(self.out, "sent: tx %s\n", hash)
	if stake, err := self.stakeOf(ctx, plan.mirror); err == nil {
		fmt.Fprintf(self.out, "  wallet's stake now:  %s rao on the hotkey\n", stake)
	}
	if stake, err := self.stakeOf(ctx, plan.destination); err == nil {
		fmt.Fprintf(self.out, "  vault2's stake now:  %s rao on the hotkey\n", stake)
	}
	return nil
}
