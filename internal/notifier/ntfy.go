package notifier

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"unbeholden-lnurl/internal/config"
	"unbeholden-lnurl/internal/lightning"
)

// Ntfy sends push notifications via an ntfy server.
type Ntfy struct {
	url    string
	topic  string
	token  string
	client *http.Client
}

// NewNtfy creates an Ntfy notifier.
func NewNtfy(cfg config.NtfyConfig, proxy ...*url.URL) *Ntfy {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if len(proxy) > 0 && proxy[0] != nil {
		transport.Proxy = http.ProxyURL(proxy[0])
	}
	return &Ntfy{
		url:   cfg.URL,
		topic: cfg.Topic,
		token: cfg.Token,
		client: &http.Client{
			Timeout:   10 * time.Second,
			Transport: transport,
		},
	}
}

// NotifyInvoiceCreated sends a notification when an invoice is created.
func (n *Ntfy) NotifyInvoiceCreated(amountMsat int64, _ []byte, address, memo string) {
	amountSats := amountMsat / 1000
	body := fmt.Sprintf("Invoice created: %d sats for %s", amountSats, address)
	if memo != "" {
		body = fmt.Sprintf("Invoice created: %d sats for %s: %s", amountSats, address, memo)
	}
	n.sendOrLog("Invoice created", body)
}

// NotifyPayment sends a notification for a settled payment.
func (n *Ntfy) NotifyPayment(invoice lightning.Settled) error {
	amountSats := invoice.AmountMsat / 1000
	body := fmt.Sprintf("Received %d sats", amountSats)
	if invoice.Memo != "" {
		body = fmt.Sprintf("Received %d sats: %s", amountSats, invoice.Memo)
	}
	return n.send("Payment received", body)
}

// NotifySent sends a notification for a completed outgoing payment. ref
// names who made it. destination is shown only when it is a Lightning
// Address, not an invoice.
func (n *Ntfy) NotifySent(status lightning.PaymentStatus, amountMsat int64, destination, ref string) {
	title, verb := "Payment sent", "Sent"
	if status == lightning.PaymentFailed {
		title, verb = "Payment failed", "Failed to send"
	}
	to := ""
	if strings.Contains(destination, "@") {
		to = " to " + destination
	}
	n.sendOrLog(title, fmt.Sprintf("%s %d sats%s (%s)", verb, amountMsat/1000, to, ref))
}

func (n *Ntfy) send(title, body string) error {
	url := fmt.Sprintf("%s/%s", n.url, n.topic)
	req, err := http.NewRequest("POST", url, bytes.NewBufferString(body))
	if err != nil {
		return fmt.Errorf("ntfy: create request: %w", err)
	}
	req.Header.Set("Title", title)
	if n.token != "" {
		req.Header.Set("Authorization", "Bearer "+n.token)
	}

	resp, err := n.client.Do(req)
	if err != nil {
		return fmt.Errorf("ntfy: send: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("ntfy: unexpected status code: %d", resp.StatusCode)
	}
	return nil
}

func (n *Ntfy) sendOrLog(title, body string) {
	if err := n.send(title, body); err != nil {
		slog.Warn("notification failed", "title", title, "err", err)
	}
}
