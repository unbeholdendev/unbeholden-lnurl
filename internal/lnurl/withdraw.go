package lnurl

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"unbeholden-lnurl/internal/atomicfile"
	"unbeholden-lnurl/internal/bolt11"
	"unbeholden-lnurl/internal/config"
	"unbeholden-lnurl/internal/lightning"

	"github.com/btcsuite/btcd/chaincfg"
)

const k1TTL = 5 * time.Minute

// PayTimeout bounds how long a withdraw claim waits for its payment.
const PayTimeout = 2 * time.Minute

// Payer pays out vouchers and tracks the payouts.
type Payer interface {
	// PayVoucher pays bolt11 for voucher id. An error means nothing was sent.
	PayVoucher(ctx context.Context, id, bolt11 string, amountMsat int64) (lightning.PaymentStatus, error)
	// VoucherFailed reports whether a payout for voucher id started at or
	// after since and failed.
	VoucherFailed(id string, since time.Time) bool
}

// WithdrawHandler handles LNURL-withdraw protocol requests.
type WithdrawHandler struct {
	vouchers  []config.Voucher
	byToken   map[string]config.Voucher
	k1Key     []byte
	network   *chaincfg.Params
	payer     Payer
	statePath string

	mu      sync.Mutex
	claimed map[string]ClaimedInfo
}

// ClaimedInfo records when a voucher was claimed.
type ClaimedInfo struct {
	ClaimedAt  time.Time `json:"claimed_at"`
	AmountMsat int64     `json:"amount_msat"`
}

type stateFile struct {
	Claimed map[string]ClaimedInfo `json:"claimed"`
}

type withdrawRequest struct {
	Tag                string `json:"tag"`
	Callback           string `json:"callback"`
	K1                 string `json:"k1"`
	DefaultDescription string `json:"defaultDescription"`
	MinWithdrawable    int64  `json:"minWithdrawable"`
	MaxWithdrawable    int64  `json:"maxWithdrawable"`
}

// NewWithdrawHandler creates a WithdrawHandler that signs k1 values with
// k1Key, accepts invoices for network and records claims in statePath. It
// fails if statePath exists but cannot be read. A nil payer only lists
// vouchers.
func NewWithdrawHandler(vouchers []config.Voucher, k1Key []byte, network *chaincfg.Params, payer Payer, statePath string) (*WithdrawHandler, error) {
	h := &WithdrawHandler{
		vouchers:  vouchers,
		byToken:   make(map[string]config.Voucher, len(vouchers)),
		k1Key:     k1Key,
		network:   network,
		payer:     payer,
		statePath: statePath,
		claimed:   make(map[string]ClaimedInfo),
	}
	for _, v := range vouchers {
		h.byToken[v.Token] = v
	}
	if err := h.loadState(); err != nil {
		return nil, fmt.Errorf("load withdraw state: %w", err)
	}
	return h, nil
}

// HandleFirst handles GET /lnurl/withdraw/{token}.
func (h *WithdrawHandler) HandleFirst(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	voucher, ok := h.byToken[token]
	if !ok {
		http.NotFound(w, r)
		return
	}

	h.mu.Lock()
	claimed := h.claimedLocked(voucher.ID)
	h.mu.Unlock()
	if claimed {
		writeError(w, "this voucher has already been claimed")
		return
	}

	writeJSON(w, withdrawRequest{
		Tag:                "withdrawRequest",
		Callback:           fmt.Sprintf("%s/lnurl/withdraw/%s/claim", hostURL(r.Host), token),
		K1:                 hex.EncodeToString(h.signK1(voucher.ID, uint64(time.Now().Add(k1TTL).Unix()))),
		DefaultDescription: voucher.Description,
		MinWithdrawable:    voucher.Amount,
		MaxWithdrawable:    voucher.Amount,
	})
}

// HandleClaim handles GET /lnurl/withdraw/{token}/claim?k1=X&pr=X.
func (h *WithdrawHandler) HandleClaim(w http.ResponseWriter, r *http.Request) {
	k1 := r.URL.Query().Get("k1")
	pr := r.URL.Query().Get("pr")
	if k1 == "" || pr == "" {
		writeError(w, "missing k1 or pr parameter")
		return
	}

	voucher, ok := h.byToken[r.PathValue("token")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if err := h.verifyK1(voucher.ID, k1); err != nil {
		writeError(w, err.Error())
		return
	}
	if err := validateBolt11(pr, voucher.Amount, h.network); err != nil {
		slog.Info("withdraw invoice rejected", "voucher", voucher.ID, "err", err)
		writeError(w, fmt.Sprintf("invalid invoice: %v", err))
		return
	}

	h.mu.Lock()
	if h.claimedLocked(voucher.ID) {
		h.mu.Unlock()
		writeError(w, "this voucher has already been claimed")
		return
	}
	claimedAt := time.Now().UTC()
	h.claimed[voucher.ID] = ClaimedInfo{ClaimedAt: claimedAt, AmountMsat: voucher.Amount}
	err := h.saveStateLocked()
	if err != nil && !errors.Is(err, atomicfile.ErrUncertain) {
		delete(h.claimed, voucher.ID)
	}
	h.mu.Unlock()
	if err != nil {
		slog.Error("withdraw not paid: failed to save claim", "voucher", voucher.ID, "err", err)
		writeError(w, "failed to record claim")
		return
	}

	payout, err := h.payer.PayVoucher(r.Context(), voucher.ID, pr, voucher.Amount)
	if err != nil || payout == lightning.PaymentFailed {
		if err != nil {
			slog.Warn("withdraw not paid", "voucher", voucher.ID, "err", err)
		}
		if err := h.release(voucher.ID, claimedAt); err != nil {
			slog.Error("withdraw release not saved", "voucher", voucher.ID, "err", err)
		}
		writeError(w, "payment failed")
		return
	}
	if payout == lightning.PaymentPending {
		writeError(w, "payment outcome unknown")
		return
	}
	writeJSON(w, status{Status: "OK"})
}

// claimedLocked reports whether voucher id is claimed, first releasing a claim
// whose payout has since failed.
func (h *WithdrawHandler) claimedLocked(id string) bool {
	info, ok := h.claimed[id]
	if !ok {
		return false
	}
	if h.payer == nil || !h.payer.VoucherFailed(id, info.ClaimedAt) {
		return true
	}
	if err := h.releaseLocked(id, info); err != nil {
		slog.Error("withdraw release not saved", "voucher", id, "err", err)
		return true
	}
	return false
}

// release removes the claim on voucher id made at claimedAt, unless a newer
// claim has replaced it.
func (h *WithdrawHandler) release(id string, claimedAt time.Time) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	info, ok := h.claimed[id]
	if !ok || !info.ClaimedAt.Equal(claimedAt) {
		return nil
	}
	return h.releaseLocked(id, info)
}

func (h *WithdrawHandler) releaseLocked(id string, info ClaimedInfo) error {
	delete(h.claimed, id)
	if err := h.saveStateLocked(); err != nil {
		h.claimed[id] = info
		return err
	}
	return nil
}

// signK1 returns expiry as big-endian Unix seconds followed by a MAC binding
// it to the voucher, so claims need no server-side k1 state.
func (h *WithdrawHandler) signK1(voucherID string, expiry uint64) []byte {
	b := binary.BigEndian.AppendUint64(make([]byte, 0, 40), expiry)
	mac := hmac.New(sha256.New, h.k1Key)
	mac.Write(b)
	mac.Write([]byte(voucherID))
	return mac.Sum(b)[:32]
}

func (h *WithdrawHandler) verifyK1(voucherID, k1 string) error {
	b, err := hex.DecodeString(k1)
	if err != nil || len(b) != 32 {
		return errors.New("invalid k1")
	}
	expiry := binary.BigEndian.Uint64(b)
	if !hmac.Equal(b, h.signK1(voucherID, expiry)) {
		return errors.New("invalid k1")
	}
	if uint64(time.Now().Unix()) > expiry {
		return errors.New("k1 expired, please try again")
	}
	return nil
}

// validateBolt11 checks that payReq is an unexpired invoice for network whose
// amount is expectedAmountMsat.
func validateBolt11(payReq string, expectedAmountMsat int64, network *chaincfg.Params) error {
	invoice, err := bolt11.Decode(payReq, network)
	if err != nil {
		return fmt.Errorf("invalid invoice: %w", err)
	}
	if time.Since(invoice.Timestamp) > invoice.Expiry {
		return fmt.Errorf("invoice has expired")
	}
	if invoice.AmountMsat == nil {
		return errors.New("invoice must specify an amount")
	}
	if amount := int64(*invoice.AmountMsat); amount != expectedAmountMsat {
		return fmt.Errorf("invoice amount %d msat does not match voucher amount %d msat", amount, expectedAmountMsat)
	}
	return nil
}

func (h *WithdrawHandler) loadState() error {
	data, err := os.ReadFile(h.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var state stateFile
	if err := json.Unmarshal(data, &state); err != nil {
		return err
	}
	if state.Claimed != nil {
		h.claimed = state.Claimed
	}
	return nil
}

func (h *WithdrawHandler) saveStateLocked() error {
	data, err := json.MarshalIndent(stateFile{Claimed: h.claimed}, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.WriteDurable(h.statePath, data)
}

// UnclaimedVouchers returns all vouchers that have not been claimed, with their full URLs.
func (h *WithdrawHandler) UnclaimedVouchers() []VoucherStatus {
	h.mu.Lock()
	defer h.mu.Unlock()

	var result []VoucherStatus
	for _, v := range h.vouchers {
		if !h.claimedLocked(v.ID) {
			url := fmt.Sprintf("%s/lnurl/withdraw/%s", hostURL(v.Domain), v.Token)
			lnurl, _ := LNURLEncode(url)
			result = append(result, VoucherStatus{
				ID:     v.ID,
				Amount: v.Amount,
				URL:    url,
				LNURL:  lnurl,
			})
		}
	}
	return result
}

// VoucherStatus represents an unclaimed voucher with its public URL.
type VoucherStatus struct {
	ID     string
	Amount int64
	URL    string
	LNURL  string // bech32-encoded lnurl
}
