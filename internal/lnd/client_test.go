package lnd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"unbeholden-lnurl/internal/lnd/lnrpc"
	"unbeholden-lnurl/internal/lnd/routerrpc"

	"unbeholden-lnurl/internal/lightning"
)

type fakeLightning struct {
	lnrpc.LightningClient
	listed    []*lnrpc.Invoice
	streamed  []*lnrpc.Invoice
	streamCtx context.Context
	network   string
	lookup    map[string]*lnrpc.Invoice
}

func (f *fakeLightning) LookupInvoice(_ context.Context, req *lnrpc.PaymentHash, _ ...grpc.CallOption) (*lnrpc.Invoice, error) {
	invoice, ok := f.lookup[string(req.RHash)]
	if !ok {
		return nil, status.Error(codes.NotFound, "unable to locate invoice")
	}
	return invoice, nil
}

func (f *fakeLightning) ListInvoices(_ context.Context, req *lnrpc.ListInvoiceRequest, _ ...grpc.CallOption) (*lnrpc.ListInvoiceResponse, error) {
	if req.IndexOffset >= uint64(len(f.listed)) {
		return &lnrpc.ListInvoiceResponse{}, nil
	}
	next := req.IndexOffset + 1
	return &lnrpc.ListInvoiceResponse{Invoices: f.listed[req.IndexOffset:next], LastIndexOffset: next}, nil
}

func (f *fakeLightning) SubscribeInvoices(ctx context.Context, _ *lnrpc.InvoiceSubscription, _ ...grpc.CallOption) (lnrpc.Lightning_SubscribeInvoicesClient, error) {
	f.streamCtx = ctx
	return &fakeStream{invoices: f.streamed}, nil
}

type fakeStream struct {
	grpc.ClientStream
	invoices []*lnrpc.Invoice
}

func (s *fakeStream) Recv() (*lnrpc.Invoice, error) {
	if len(s.invoices) == 0 {
		return nil, io.EOF
	}
	inv := s.invoices[0]
	s.invoices = s.invoices[1:]
	return inv, nil
}

func settled(index uint64) *lnrpc.Invoice {
	return &lnrpc.Invoice{State: lnrpc.Invoice_SETTLED, SettleIndex: index, AmtPaidMsat: int64(index), RHash: []byte{byte(index)}, SettleDate: int64(index)}
}

type delivery struct{ amountMsat, resume uint64 }

func collect(t *testing.T, f *fakeLightning, from uint64) []delivery {
	t.Helper()
	var got []delivery
	(&Client{lightning: f}).SubscribeInvoices(context.Background(), from, func(invoice lightning.Settled, resume uint64) error {
		if invoice.PaymentHash[0] != byte(invoice.AmountMsat) || invoice.SettledAt.Unix() != invoice.AmountMsat {
			t.Errorf("invoice %d: hash %x, settled at %v", invoice.AmountMsat, invoice.PaymentHash, invoice.SettledAt)
		}
		got = append(got, delivery{uint64(invoice.AmountMsat), resume})
		return nil
	})
	return got
}

func TestSubscribeInvoices_FromZeroReplaysSettledInvoices(t *testing.T) {
	f := &fakeLightning{
		listed:   []*lnrpc.Invoice{settled(2), {State: lnrpc.Invoice_OPEN}, settled(1)},
		streamed: []*lnrpc.Invoice{settled(3)},
	}
	want := []delivery{{1, 0}, {2, 0}, {3, 3}}
	if got := collect(t, f, 0); !slices.Equal(got, want) {
		t.Fatalf("delivered %v, want %v", got, want)
	}
}

// A is listed while open, then settles at 1, and B at 2, before the next page.
func TestSubscribeInvoices_FromZeroKeepsSettlementsDuringListing(t *testing.T) {
	f := &fakeLightning{
		listed:   []*lnrpc.Invoice{{State: lnrpc.Invoice_OPEN}, settled(2)},
		streamed: []*lnrpc.Invoice{settled(1), settled(2), settled(3)},
	}
	want := []delivery{{2, 0}, {1, 1}, {3, 3}}
	if got := collect(t, f, 0); !slices.Equal(got, want) {
		t.Fatalf("delivered %v, want %v", got, want)
	}
}

func TestSubscribeInvoices_CallbackErrorCancelsStream(t *testing.T) {
	f := &fakeLightning{streamed: []*lnrpc.Invoice{settled(4)}}
	c := &Client{lightning: f}

	errStop := errors.New("stop")
	err := c.SubscribeInvoices(context.Background(), 3, func(lightning.Settled, uint64) error { return errStop })
	if !errors.Is(err, errStop) {
		t.Fatalf("err = %v, want %v", err, errStop)
	}
	if f.streamCtx.Err() == nil {
		t.Fatal("stream context still live after SubscribeInvoices returned")
	}
}

type fakeRouter struct {
	routerrpc.RouterClient
	updates []*lnrpc.Payment
	err     error
}

func (f *fakeRouter) SendPaymentV2(context.Context, *routerrpc.SendPaymentRequest, ...grpc.CallOption) (routerrpc.Router_SendPaymentV2Client, error) {
	return &fakePaymentStream{updates: f.updates, err: f.err}, nil
}

func (f *fakeRouter) TrackPaymentV2(_ context.Context, req *routerrpc.TrackPaymentRequest, _ ...grpc.CallOption) (routerrpc.Router_TrackPaymentV2Client, error) {
	if req.NoInflightUpdates {
		return nil, errors.New("no_inflight_updates waits for a final status")
	}
	return &fakePaymentStream{updates: f.updates, err: f.err}, nil
}

type fakePaymentStream struct {
	grpc.ClientStream
	updates []*lnrpc.Payment
	err     error
}

func (s *fakePaymentStream) Recv() (*lnrpc.Payment, error) {
	if len(s.updates) == 0 {
		return nil, s.err
	}
	p := s.updates[0]
	s.updates = s.updates[1:]
	return p, nil
}

func TestSendPayment_Outcomes(t *testing.T) {
	inFlight := &lnrpc.Payment{Status: lnrpc.Payment_IN_FLIGHT}
	cases := map[string]struct {
		router     *fakeRouter
		wantErr    bool
		wantFailed bool
	}{
		"succeeded":     {router: &fakeRouter{updates: []*lnrpc.Payment{inFlight, {Status: lnrpc.Payment_SUCCEEDED, PaymentPreimage: "0102", FeeMsat: 7}}}},
		"failed":        {router: &fakeRouter{updates: []*lnrpc.Payment{inFlight, {Status: lnrpc.Payment_FAILED}}}, wantErr: true, wantFailed: true},
		"stream error":  {router: &fakeRouter{updates: []*lnrpc.Payment{inFlight}, err: io.ErrUnexpectedEOF}, wantErr: true},
		"already paid":  {router: &fakeRouter{err: status.Error(codes.AlreadyExists, "invoice is already paid")}, wantErr: true, wantFailed: true},
		"in transition": {router: &fakeRouter{err: status.Error(codes.AlreadyExists, "payment is in transition")}, wantErr: true, wantFailed: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			payment, err := (&Client{router: tc.router}).SendPayment(context.Background(), "lnbc", []byte("hash"), 10000)
			if (err != nil) != tc.wantErr || errors.Is(err, lightning.ErrPaymentFailed) != tc.wantFailed {
				t.Fatalf("err = %v, want error %v, definite failure %v", err, tc.wantErr, tc.wantFailed)
			}
			if err == nil && (payment.Status != lightning.PaymentSucceeded || !bytes.Equal(payment.Preimage, []byte{1, 2}) || payment.FeeMsat != 7) {
				t.Fatalf("payment = %+v", payment)
			}
		})
	}
}

func TestLookupPayment(t *testing.T) {
	cases := map[string]struct {
		router *fakeRouter
		want   lightning.PaymentStatus
		err    error
	}{
		"in flight":     {router: &fakeRouter{updates: []*lnrpc.Payment{{Status: lnrpc.Payment_IN_FLIGHT, PaymentRequest: "lnbc1"}}}, want: lightning.PaymentPending},
		"succeeded":     {router: &fakeRouter{updates: []*lnrpc.Payment{{Status: lnrpc.Payment_SUCCEEDED, PaymentPreimage: "0102", PaymentRequest: "lnbc1"}}}, want: lightning.PaymentSucceeded},
		"failed":        {router: &fakeRouter{updates: []*lnrpc.Payment{{Status: lnrpc.Payment_FAILED, PaymentRequest: "lnbc1"}}}, want: lightning.PaymentFailed},
		"unknown":       {router: &fakeRouter{err: status.Error(codes.NotFound, "payment isn't initiated")}, err: lightning.ErrPaymentNotFound},
		"other request": {router: &fakeRouter{updates: []*lnrpc.Payment{{Status: lnrpc.Payment_SUCCEEDED, PaymentPreimage: "0102", PaymentRequest: "lnbc2"}}}, err: lightning.ErrPaymentNotFound},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			payment, err := (&Client{router: tc.router}).LookupPayment(context.Background(), []byte("hash"), "LNBC1")
			if !errors.Is(err, tc.err) || payment.Status != tc.want {
				t.Fatalf("LookupPayment = %+v, %v; want %s, %v", payment, err, tc.want, tc.err)
			}
		})
	}
}

func (f *fakeLightning) GetInfo(context.Context, *lnrpc.GetInfoRequest, ...grpc.CallOption) (*lnrpc.GetInfoResponse, error) {
	return &lnrpc.GetInfoResponse{Chains: []*lnrpc.Chain{{Network: f.network}}}, nil
}

func TestNetwork(t *testing.T) {
	for network, want := range map[string]string{"mainnet": "mainnet", "testnet": "testnet3", "signet": "signet", "regtest": "regtest"} {
		params, err := (&Client{lightning: &fakeLightning{network: network}}).Network(context.Background())
		if err != nil || params.Name != want {
			t.Errorf("Network() for %s = %v, %v; want %s", network, params, err, want)
		}
	}
	if _, err := (&Client{lightning: &fakeLightning{network: "litecoin"}}).Network(context.Background()); err == nil {
		t.Error("expected error for unknown network")
	}
}

func TestLookupInvoice(t *testing.T) {
	c := &Client{lightning: &fakeLightning{lookup: map[string]*lnrpc.Invoice{
		"canceled": {State: lnrpc.Invoice_CANCELED},
		"open":     {PaymentRequest: "lnbc1", RPreimage: []byte("secret"), State: lnrpc.Invoice_OPEN},
		"settled":  {PaymentRequest: "lnbc2", RPreimage: []byte("secret"), State: lnrpc.Invoice_SETTLED},
	}}}
	ctx := context.Background()

	open, err := c.LookupInvoice(ctx, []byte("open"))
	if err != nil || open.Expired || open.Settled || open.Preimage != nil || open.PaymentRequest != "lnbc1" {
		t.Fatalf("open = %+v, %v", open, err)
	}
	settled, err := c.LookupInvoice(ctx, []byte("settled"))
	if err != nil || settled.Expired || !settled.Settled || string(settled.Preimage) != "secret" {
		t.Fatalf("settled = %+v, %v", settled, err)
	}
	canceled, err := c.LookupInvoice(ctx, []byte("canceled"))
	if err != nil || !canceled.Expired || canceled.Settled {
		t.Fatalf("canceled = %+v, %v", canceled, err)
	}
	if _, err := c.LookupInvoice(ctx, []byte("missing")); !errors.Is(err, lightning.ErrInvoiceNotFound) {
		t.Fatalf("missing: err = %v, want ErrInvoiceNotFound", err)
	}
}
