package notifier

import (
	"slices"
	"testing"

	"unbeholden-lnurl/internal/lightning"
)

func TestNtfyInvoiceAndSentEvents(t *testing.T) {
	n, delivered := ntfyServer(t, func(string) bool { return false })
	n.NotifyInvoiceCreated(1500, nil, "bob@example.com", "hi")
	n.NotifySent(lightning.PaymentSucceeded, 2500, "lnbc25n1invoice", "voucher tip")
	want := []string{"Invoice created: 1 sats for bob@example.com: hi", "Sent 2 sats (voucher tip)"}
	if !slices.Equal(*delivered, want) {
		t.Fatalf("delivered = %q, want %q", *delivered, want)
	}
}
