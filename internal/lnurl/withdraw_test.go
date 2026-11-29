package lnurl

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"unbeholden-lnurl/internal/config"
	"unbeholden-lnurl/internal/lightning"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil/bech32"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
)

type fakeNode struct {
	mu       sync.Mutex
	pay      func() (lightning.PaymentStatus, error)
	failedAt map[string]time.Time
	payments int
	notified []string
	invoices map[string]lightning.Invoice
	last     string
	// description and memo are those of the last invoice added.
	description, memo string
}

func (f *fakeNode) PayVoucher(_ context.Context, id, _ string, _ int64) (lightning.PaymentStatus, error) {
	f.mu.Lock()
	f.payments++
	pay := f.pay
	f.mu.Unlock()
	if pay != nil {
		return pay()
	}
	return lightning.PaymentSucceeded, nil
}

func (f *fakeNode) fail(id string, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failedAt == nil {
		f.failedAt = map[string]time.Time{}
	}
	f.failedAt[id] = at
}

func (f *fakeNode) VoucherFailed(id string, since time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	at, ok := f.failedAt[id]
	return ok && !at.Before(since)
}

func (f *fakeNode) AddInvoice(_ context.Context, amountMsat int64, description, memo string) (lightning.Invoice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.description, f.memo = description, memo
	if f.invoices == nil {
		f.invoices = map[string]lightning.Invoice{}
	}
	hash := make([]byte, 32)
	hash[0] = byte(len(f.invoices) + 1)
	invoice := lightning.Invoice{PaymentRequest: fmt.Sprintf("lnbc-%d-%s", amountMsat, memo), PaymentHash: hash}
	f.last = hex.EncodeToString(hash)
	f.invoices[f.last] = invoice
	return invoice, nil
}

func (f *fakeNode) LookupInvoice(_ context.Context, paymentHash []byte) (lightning.Invoice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	invoice, ok := f.invoices[hex.EncodeToString(paymentHash)]
	if !ok {
		return lightning.Invoice{}, lightning.ErrInvoiceNotFound
	}
	return invoice, nil
}

func (f *fakeNode) lastHash() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.last
}

func (f *fakeNode) settle(hash string, preimage []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	invoice := f.invoices[hash]
	invoice.Settled = true
	invoice.Preimage = preimage
	f.invoices[hash] = invoice
}

func (f *fakeNode) NotifyInvoiceCreated(amountMsat int64, hash []byte, address, comment string, payer PayerData) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notified = append(f.notified, fmt.Sprintf("invoice %d %x %s %s %s %s", amountMsat, hash, address, comment, payer.Name, payer.Identifier))
}

var testVoucher = config.Voucher{ID: "tip-001", Token: "abc123", Domain: "example.com", Description: "tip", Amount: 1_000_000}

func newWithdraw(t *testing.T, node *fakeNode, statePath string) *WithdrawHandler {
	t.Helper()
	h, err := NewWithdrawHandler([]config.Voucher{testVoucher}, []byte("k1 key"), &chaincfg.MainNetParams, node, statePath)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func invoice(t *testing.T, net *chaincfg.Params, amountMsat int64, extraFields ...[]byte) string {
	t.Helper()
	key, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	var hash [32]byte
	rand.Read(hash[:])
	hrp := fmt.Sprintf("ln%s%dp", net.Bech32HRPSegwit, amountMsat*10)
	if net.Name == "signet" {
		hrp = fmt.Sprintf("lntbs%dp", amountMsat*10)
	}
	if net.Name == "regtest" {
		hrp = fmt.Sprintf("lnbcrt%dp", amountMsat*10)
	}
	if amountMsat == 0 {
		hrp = "ln" + net.Bech32HRPSegwit
	}
	data := make([]byte, 7)
	now := uint64(time.Now().Unix())
	for i := 6; i >= 0; i-- {
		data[i] = byte(now & 31)
		now >>= 5
	}
	hashWords, _ := bech32.ConvertBits(hash[:], 8, 5, true)
	data = append(data, 1, 1, 20)
	data = append(data, hashWords...)
	desc, _ := bech32.ConvertBits([]byte("tip"), 8, 5, true)
	data = append(data, 13, 0, byte(len(desc)))
	data = append(data, desc...)
	for _, fields := range extraFields {
		data = append(data, fields...)
	}
	payload, _ := bech32.ConvertBits(data, 5, 8, true)
	signature := ecdsa.SignCompact(key, chainhash.HashB(append([]byte(hrp), payload...)), true)
	signature = append(signature[1:], signature[0]-31)
	words, _ := bech32.ConvertBits(signature, 8, 5, true)
	pr, err := bech32.Encode(hrp, append(data, words...))
	if err != nil {
		t.Fatal(err)
	}
	return pr
}

func call(t *testing.T, ctx context.Context, handler http.HandlerFunc, target, token string) map[string]any {
	t.Helper()
	req := httptest.NewRequestWithContext(ctx, "GET", target, nil)
	req.SetPathValue("token", token)
	rec := httptest.NewRecorder()
	handler(rec, req)
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return resp
}

func first(t *testing.T, h *WithdrawHandler) map[string]any {
	t.Helper()
	return call(t, context.Background(), h.HandleFirst, "https://example.com/lnurl/withdraw/abc123", testVoucher.Token)
}

func claimWith(t *testing.T, ctx context.Context, h *WithdrawHandler, k1, pr string) map[string]any {
	t.Helper()
	q := url.Values{"k1": {k1}, "pr": {pr}}
	return call(t, ctx, h.HandleClaim, "https://example.com/lnurl/withdraw/abc123/claim?"+q.Encode(), testVoucher.Token)
}

func claim(t *testing.T, h *WithdrawHandler) map[string]any {
	t.Helper()
	resp := first(t, h)
	k1, _ := resp["k1"].(string)
	if k1 == "" {
		return resp
	}
	return claimWith(t, context.Background(), h, k1, invoice(t, &chaincfg.MainNetParams, testVoucher.Amount))
}

func claimedOnDisk(t *testing.T, statePath string) bool {
	t.Helper()
	h, err := NewWithdrawHandler([]config.Voucher{testVoucher}, nil, nil, nil, statePath)
	if err != nil {
		t.Fatal(err)
	}
	return len(h.UnclaimedVouchers()) == 0
}

func wantStatus(t *testing.T, resp map[string]any, status, reason string) {
	t.Helper()
	if resp["status"] != status || (reason != "" && resp["reason"] != reason) {
		t.Fatalf("response = %v, want status %s reason %q", resp, status, reason)
	}
}

func TestWithdraw_ClaimPaysOnce(t *testing.T) {
	node := &fakeNode{}
	statePath := filepath.Join(t.TempDir(), "state.json")
	h := newWithdraw(t, node, statePath)

	resp := first(t, h)
	if resp["tag"] != "withdrawRequest" || resp["callback"] != "https://example.com/lnurl/withdraw/abc123/claim" || resp["maxWithdrawable"] != float64(testVoucher.Amount) {
		t.Fatalf("withdraw request = %v", resp)
	}
	wantStatus(t, claimWith(t, context.Background(), h, resp["k1"].(string), invoice(t, &chaincfg.MainNetParams, testVoucher.Amount)), "OK", "")
	wantStatus(t, claim(t, h), "ERROR", "this voucher has already been claimed")

	if node.payments != 1 {
		t.Fatalf("payments = %d, want 1", node.payments)
	}
	if !claimedOnDisk(t, statePath) {
		t.Fatal("claim not persisted")
	}
}

func TestWithdraw_ConcurrentClaimsPayOnce(t *testing.T) {
	node := &fakeNode{}
	h := newWithdraw(t, node, filepath.Join(t.TempDir(), "state.json"))
	k1 := first(t, h)["k1"].(string)
	pr := invoice(t, &chaincfg.MainNetParams, testVoucher.Amount)

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { claimWith(t, context.Background(), h, k1, pr) })
	}
	wg.Wait()
	if node.payments != 1 {
		t.Fatalf("payments = %d, want 1", node.payments)
	}
}

func TestWithdraw_UnknownOutcomeKeepsClaim(t *testing.T) {
	node := &fakeNode{pay: func() (lightning.PaymentStatus, error) { return lightning.PaymentPending, nil }}
	statePath := filepath.Join(t.TempDir(), "state.json")
	h := newWithdraw(t, node, statePath)

	wantStatus(t, claim(t, h), "ERROR", "payment outcome unknown")
	wantStatus(t, claim(t, h), "ERROR", "this voucher has already been claimed")
	if node.payments != 1 {
		t.Fatalf("payments = %d, want 1", node.payments)
	}
	if !claimedOnDisk(t, statePath) {
		t.Fatal("claim with unknown outcome not persisted")
	}
}

func TestWithdraw_LaterFailureReleases(t *testing.T) {
	node := &fakeNode{pay: func() (lightning.PaymentStatus, error) { return lightning.PaymentPending, nil }}
	statePath := filepath.Join(t.TempDir(), "state.json")
	h := newWithdraw(t, node, statePath)
	wantStatus(t, claim(t, h), "ERROR", "payment outcome unknown")

	node.fail(testVoucher.ID, time.Now().Add(-time.Hour))
	wantStatus(t, first(t, h), "ERROR", "this voucher has already been claimed")

	node.fail(testVoucher.ID, time.Now())
	if resp := first(t, h); resp["tag"] != "withdrawRequest" {
		t.Fatalf("voucher still claimed after its payout failed: %v", resp)
	}
	if claimedOnDisk(t, statePath) {
		t.Fatal("release not persisted")
	}
	node.pay = nil
	wantStatus(t, claim(t, h), "OK", "")
}

func TestWithdraw_FailedAttemptKeepsNewerClaim(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	node := &fakeNode{}
	h := newWithdraw(t, node, statePath)
	var newer map[string]any
	node.pay = func() (lightning.PaymentStatus, error) {
		node.fail(testVoucher.ID, time.Now())
		node.pay = nil
		newer = claim(t, h)
		return lightning.PaymentFailed, nil
	}
	wantStatus(t, claim(t, h), "ERROR", "payment failed")
	wantStatus(t, newer, "OK", "")
	if !claimedOnDisk(t, statePath) {
		t.Fatal("failed attempt released the newer, paid claim")
	}
}

func TestWithdraw_DefiniteFailureReleases(t *testing.T) {
	for name, pay := range map[string]func() (lightning.PaymentStatus, error){
		"failed":   func() (lightning.PaymentStatus, error) { return lightning.PaymentFailed, nil },
		"not sent": func() (lightning.PaymentStatus, error) { return "", errors.New("invoice already paid or being paid") },
	} {
		t.Run(name, func(t *testing.T) {
			statePath := filepath.Join(t.TempDir(), "state.json")
			node := &fakeNode{pay: pay}
			h := newWithdraw(t, node, statePath)

			wantStatus(t, claim(t, h), "ERROR", "payment failed")
			if claimedOnDisk(t, statePath) {
				t.Fatal("failed claim still persisted")
			}
			node.pay = nil
			wantStatus(t, claim(t, h), "OK", "")
		})
	}
}

func TestWithdraw_ClaimPersistedBeforePaying(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	var persisted bool
	node := &fakeNode{pay: func() (lightning.PaymentStatus, error) {
		persisted = claimedOnDisk(t, statePath)
		return lightning.PaymentSucceeded, nil
	}}
	wantStatus(t, claim(t, newWithdraw(t, node, statePath)), "OK", "")
	if !persisted {
		t.Fatal("claim was not on disk while paying")
	}
}

func TestWithdraw_NoPaymentWhenClaimCannotBePersisted(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	node := &fakeNode{}
	h := newWithdraw(t, node, filepath.Join(dir, "state.json"))
	if err := os.WriteFile(dir, nil, 0600); err != nil {
		t.Fatal(err)
	}

	wantStatus(t, claim(t, h), "ERROR", "")
	if node.payments != 0 {
		t.Fatalf("payments = %d, want 0", node.payments)
	}
	if len(h.UnclaimedVouchers()) != 1 {
		t.Fatal("voucher left claimed though nothing was paid")
	}
}

func TestNewWithdrawHandler_CorruptStateFails(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(statePath, []byte(`{"claimed":`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWithdrawHandler([]config.Voucher{testVoucher}, nil, nil, nil, statePath); err == nil {
		t.Fatal("expected error for corrupt state")
	}
}

func TestWithdraw_RejectsBadClaims(t *testing.T) {
	h := newWithdraw(t, &fakeNode{}, filepath.Join(t.TempDir(), "state.json"))
	k1 := first(t, h)["k1"].(string)
	pr := invoice(t, &chaincfg.MainNetParams, testVoucher.Amount)
	tampered := []byte(k1)
	tampered[len(tampered)-1] ^= 1

	cases := map[string]struct{ k1, pr, reason string }{
		"tampered k1":   {string(tampered), pr, "invalid k1"},
		"other voucher": {hex.EncodeToString(h.signK1("tip-002", uint64(time.Now().Add(time.Minute).Unix()))), pr, "invalid k1"},
		"expired k1":    {hex.EncodeToString(h.signK1(testVoucher.ID, uint64(time.Now().Add(-time.Second).Unix()))), pr, "k1 expired, please try again"},
		"short k1":      {"abcd", pr, "invalid k1"},
		"wrong amount":  {k1, invoice(t, &chaincfg.MainNetParams, 2000), ""},
		"wrong network": {k1, invoice(t, &chaincfg.TestNet3Params, testVoucher.Amount), ""},
		"garbage":       {k1, "lnbc1invalid", ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			wantStatus(t, claimWith(t, context.Background(), h, tc.k1, tc.pr), "ERROR", tc.reason)
		})
	}
	wantStatus(t, claimWith(t, context.Background(), h, k1, pr), "OK", "")
}

func TestValidateBolt11(t *testing.T) {
	for _, network := range []*chaincfg.Params{&chaincfg.MainNetParams, &chaincfg.TestNet3Params, &chaincfg.SigNetParams, &chaincfg.RegressionNetParams} {
		t.Run(network.Name, func(t *testing.T) {
			request := invoice(t, network, 12345)
			if err := validateBolt11(request, 12345, network); err != nil {
				t.Fatal(err)
			}
			if err := validateBolt11(request, 12346, network); err == nil {
				t.Fatal("accepted wrong amount")
			}
		})
	}
	const expired = "lnbc1pvjluezpp5qqqsyqcyq5rqwzqfqqqsyqcyq5rqwzqfqqqsyqcyq5rqwzqfqypqdpl2pkx2ctnv5sxxmmwwd5kgetjypeh2ursdae8g6twvus8g6rfwvs8qun0dfjkxaq8rkx3yf5tcsyz3d73gafnh3cax9rn449d9p5uxz9ezhhypd0elx87sjle52x86fux2ypatgddc6k63n7erqz25le42c4u4ecky03ylcqca784w"
	if err := validateBolt11(expired, 1, &chaincfg.MainNetParams); err == nil || err.Error() != "invoice has expired" {
		t.Fatalf("expired invoice: %v", err)
	}
}

func TestWithdraw_MalformedRoutingDoesNotClaim(t *testing.T) {
	for _, tc := range []struct {
		name  string
		field []byte
	}{
		{"route hint", append([]byte{3, 0, 8}, make([]byte, 8)...)},
		{"fallback", []byte{9, 0, 0}},
		{"blinded path", []byte{20, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := &fakeNode{}
			path := filepath.Join(t.TempDir(), "state.json")
			h := newWithdraw(t, node, path)
			k1 := first(t, h)["k1"].(string)
			pr := invoice(t, &chaincfg.MainNetParams, testVoucher.Amount, tc.field)
			wantStatus(t, claimWith(t, context.Background(), h, k1, pr), "ERROR", "")
			if node.payments != 0 || len(h.UnclaimedVouchers()) != 1 || claimedOnDisk(t, path) {
				t.Fatal("malformed invoice reached payer or claimed voucher")
			}
			wantStatus(t, claim(t, h), "OK", "")
		})
	}
}

func TestOnionWithdrawURLs(t *testing.T) {
	voucher := testVoucher
	voucher.Domain = "TEST.onion:80"
	h, err := NewWithdrawHandler([]config.Voucher{voucher}, nil, nil, nil, filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	unclaimed := h.UnclaimedVouchers()
	if len(unclaimed) != 1 || unclaimed[0].URL != "http://TEST.onion:80/lnurl/withdraw/"+voucher.Token {
		t.Fatalf("vouchers = %v", unclaimed)
	}
	resp := call(t, context.Background(), h.HandleFirst, "http://TEST.onion:80/lnurl/withdraw/"+voucher.Token, voucher.Token)
	if resp["callback"] != "http://TEST.onion:80/lnurl/withdraw/"+voucher.Token+"/claim" {
		t.Fatalf("callback = %v", resp["callback"])
	}
}

func TestWithdraw_AmountlessInvoiceDoesNotReserve(t *testing.T) {
	node := &fakeNode{}
	path := filepath.Join(t.TempDir(), "state.json")
	h := newWithdraw(t, node, path)
	k1 := first(t, h)["k1"].(string)
	pr := invoice(t, &chaincfg.MainNetParams, 0)
	wantStatus(t, claimWith(t, context.Background(), h, k1, pr), "ERROR", "invalid invoice: invoice must specify an amount")
	if node.payments != 0 || len(h.UnclaimedVouchers()) != 1 {
		t.Fatal("amountless invoice reached payer or reserved voucher")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state file should be absent, got %v", err)
	}
}

func TestWithdraw_FailedReleaseKeepsClaim(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	node := &fakeNode{pay: func() (lightning.PaymentStatus, error) { return lightning.PaymentPending, nil }}
	h := newWithdraw(t, node, path)
	wantStatus(t, claim(t, h), "ERROR", "payment outcome unknown")
	node.fail(testVoucher.ID, time.Now())

	if err := os.Rename(dir, dir+"-moved"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Rename(dir+"-moved", dir) })
	if err := os.WriteFile(dir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(dir) })
	wantStatus(t, first(t, h), "ERROR", "this voucher has already been claimed")
	if !claimedOnDisk(t, filepath.Join(dir+"-moved", "state.json")) {
		t.Fatal("existing claim lost")
	}
}

func TestWithdraw_UncertainReservationPreventsPayment(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	node := &fakeNode{}
	h := newWithdraw(t, node, path)
	if err := os.Chmod(dir, 0300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0700) })
	wantStatus(t, claim(t, h), "ERROR", "failed to record claim")
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if !claimedOnDisk(t, path) {
		t.Fatal("expected the rename to take effect before the sync failure")
	}
	wantStatus(t, claim(t, h), "ERROR", "this voucher has already been claimed")
	if node.payments != 0 {
		t.Fatalf("payments = %d, want 0", node.payments)
	}
}
