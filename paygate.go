// Package paygate is one interface over Bangladesh's payment gateways —
// SSLCommerz, bKash (Tokenized Checkout) and Nagad (Online Payment API) — so
// an application starts, verifies, reconciles and refunds a payment the same
// way whichever gateway the payer picks.
//
// The package holds no state and no database. The application keeps its own
// record of each payment (an "intent") and decides what the money buys; the
// gateway packages only talk to the gateways. That split is deliberate: the
// moment money is confirmed and the moment the order is marked paid belong in
// one database transaction, and only the application owns that transaction.
//
// # The flow
//
//  1. Create the intent in your database: your own TranID (see NewTranID),
//     the amount computed by you — never taken from the payer — and status
//     "started".
//  2. Provider.Start, then send the payer to Started.RedirectURL. Keep
//     Started.GatewayRef on the intent: bKash and Nagad name the payment by
//     it, not by your TranID.
//  3. The gateway sends the payer back to your ReturnURL (and SSLCommerz also
//     posts to your NotifyURL). Find the intent with Provider.CallbackRef and
//     call Provider.Verify. Never trust the callback's own fields: a callback
//     only says which payment to ask about. Verify asks the gateway.
//  4. Check Result.Check(tranID, amount), then settle the intent and what it
//     buys in one transaction, once: a callback can arrive twice, and the
//     payer's browser and the gateway's notification race each other.
//  5. A reconciler calls Provider.Query for intents nobody heard back about:
//     the payer closed the tab, a callback was lost. For bKash this is also
//     what completes a payment the payer authorised but nobody executed.
//
// # Money
//
// Amounts are whole poisha (1 taka = 100 poisha) in an int64, never a float.
// Gateways speak taka as decimal strings; Taka and ParseTaka convert exactly.
package paygate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"
)

// Provider is one gateway account: a merchant's credentials on one gateway.
// A platform that collects for itself and lets each of its customers collect
// into their own account simply builds one Provider per account.
//
// Implementations are safe for concurrent use.
type Provider interface {
	// Name is the gateway: "sslcommerz", "bkash" or "nagad".
	Name() string

	// Start opens a checkout and says where to send the payer.
	Start(ctx context.Context, c Checkout) (Started, error)

	// CallbackRef reads which payment a callback (the payer's return, or a
	// server notification) is about. The values are the request's query and
	// form together (see CallbackValues). It proves nothing: it only finds
	// the intent to Verify.
	CallbackRef(v url.Values) Ref

	// Verify finds out from the gateway what happened to the payment the
	// callback named, completing it where the gateway needs that (bKash's
	// execute). The callback values may be nil when there are none.
	Verify(ctx context.Context, ref Ref, callback url.Values) (Result, error)

	// Query is the reconciler's call: the state of a payment nobody heard
	// back about. For bKash it also executes a payment the payer authorised.
	Query(ctx context.Context, ref Ref) (Result, error)

	// Refund returns money from a paid payment. ErrNotSupported where the
	// gateway offers no refund API to the merchant.
	Refund(ctx context.Context, r RefundRequest) (RefundResult, error)
}

// Checkout is a payment to start.
type Checkout struct {
	// TranID is the application's own ID for the payment: unique, and the
	// key every later call is matched on. NewTranID makes one every gateway
	// accepts (Nagad's order ID is the strictest: 20 letters and digits).
	TranID string
	// Amount is what the payer pays, in poisha. Compute it yourself.
	Amount int64
	// Currency defaults to "BDT", the only one these gateways take here.
	Currency string

	// Description is shown on the gateway's page where it has room for one.
	Description string

	// The payer, where the gateway asks. All optional.
	PayerName  string
	PayerPhone string
	PayerEmail string

	// ReturnURL is where the gateway sends the payer back. The gateway adds
	// its own query parameters (status and its references).
	ReturnURL string
	// NotifyURL is for a server-to-server notification where the gateway
	// sends one (SSLCommerz's IPN). Ignored by the others.
	NotifyURL string

	// Metadata is echoed back by gateways that support it (SSLCommerz's
	// value_a..value_d), e.g. to route a notification to the right tenant.
	// Untrusted when it comes back: it is a hint, never proof.
	Metadata map[string]string
}

// Started is a checkout the gateway opened.
type Started struct {
	// RedirectURL is where to send the payer (an HTTP redirect, a Custom
	// Tab, a WebView).
	RedirectURL string
	// GatewayRef is the gateway's own name for the payment (bKash's
	// paymentID, Nagad's payment reference ID, SSLCommerz's session key).
	// Keep it with the intent: Verify and Query need it.
	GatewayRef string
	// Raw is the gateway's answer, for the record.
	Raw json.RawMessage
}

// Ref names one payment.
type Ref struct {
	TranID     string
	GatewayRef string
	// GatewayTxn is the gateway's transaction ID once paid (bank_tran_id,
	// bKash trxID, Nagad issuer reference); refunds need it.
	GatewayTxn string
}

// Status is what the gateway says happened.
type Status string

const (
	// StatusPaid: the money moved.
	StatusPaid Status = "paid"
	// StatusPending: undecided — a bank that has not answered, a payment the
	// payer has not finished. Do not close the intent on it.
	StatusPending Status = "pending"
	// StatusFailed: the payment was tried and did not go through.
	StatusFailed Status = "failed"
	// StatusCanceled: the payer backed out.
	StatusCanceled Status = "canceled"
	// StatusUnknown: the gateway has no record of it (the payer never got as
	// far as paying), or its answer could not be read. Retry later; close
	// the intent only once it is old.
	StatusUnknown Status = "unknown"
)

// Final reports whether the status will not change any more.
func (s Status) Final() bool {
	return s == StatusPaid || s == StatusFailed || s == StatusCanceled
}

// Result is the gateway's account of one payment.
type Result struct {
	Status Status
	TranID string
	// Amount is what the gateway says was paid, in poisha.
	Amount   int64
	Currency string
	// GatewayRef and GatewayTxn as in Ref; GatewayTxn is set once paid.
	GatewayRef string
	GatewayTxn string
	// Method is how the payer paid, as far as the gateway says: "card",
	// "bkash", "nagad", "rocket", "upay", "bank" or "" when unknown.
	Method string
	// Fee is the gateway's charge in poisha, when the gateway reports it.
	Fee int64
	// PaidAt is when the gateway says the money moved; zero when not paid
	// or not reported.
	PaidAt time.Time
	// Message is the gateway's own words, for a log or an office screen.
	Message string
	// Review, when set, is the gateway asking the merchant to check this
	// payment by hand before delivering (SSLCommerz: risk_level 1, "hold the
	// service and collect customer verification documents"). The money did
	// move; Status is still paid.
	Review string
	// Raw is the gateway's answer, for the record: keep it.
	Raw json.RawMessage
}

// Check confirms a paid result is the payment the application expected: the
// same TranID and exactly the amount. Settle only when it returns nil. A
// mismatch is ErrMismatch: treat it as an incident, not a payment.
func (r Result) Check(tranID string, amount int64) error {
	if r.Status != StatusPaid {
		return fmt.Errorf("%w: status %s", ErrNotPaid, r.Status)
	}
	if r.TranID != "" && r.TranID != tranID {
		return fmt.Errorf("%w: gateway says tran_id %q, expected %q", ErrMismatch, r.TranID, tranID)
	}
	if r.Amount != amount {
		return fmt.Errorf("%w: gateway says %s, expected %s", ErrMismatch, Taka(r.Amount), Taka(amount))
	}
	if r.Currency != "" && r.Currency != "BDT" {
		return fmt.Errorf("%w: currency %s", ErrMismatch, r.Currency)
	}
	return nil
}

// RefundRequest returns money from a paid payment.
type RefundRequest struct {
	Ref Ref
	// Amount to return in poisha; at most what was paid.
	Amount int64
	// RefundID is the application's own ID for this refund, so a retry is
	// recognised (sent where the gateway takes one).
	RefundID string
	Reason   string
}

// RefundResult is the gateway's answer to a refund.
type RefundResult struct {
	// Status: StatusPaid once the money went back, StatusPending while the
	// gateway is processing it, StatusFailed when refused.
	Status          Status
	GatewayRefundID string
	Amount          int64
	Message         string
	Raw             json.RawMessage
}

// Errors.
var (
	// ErrNotSupported: the gateway offers no such call to merchants.
	ErrNotSupported = errors.New("paygate: not supported by this gateway")
	// ErrNotPaid: Check on a result that is not paid.
	ErrNotPaid = errors.New("paygate: not paid")
	// ErrMismatch: the gateway's answer is about another payment or another
	// amount than the application's.
	ErrMismatch = errors.New("paygate: gateway answer does not match the payment")
	// ErrInvalid: the checkout or the configuration is not usable as given.
	ErrInvalid = errors.New("paygate: invalid")
)

// GatewayError is a refusal the gateway gave, with its own code and words.
type GatewayError struct {
	Gateway string
	Code    string
	Message string
	// HTTPStatus is set when the gateway answered with a non-2xx status.
	HTTPStatus int
}

func (e *GatewayError) Error() string {
	s := e.Gateway + ": "
	if e.Code != "" {
		s += e.Code + " "
	}
	if e.Message != "" {
		s += e.Message
	} else if e.HTTPStatus != 0 {
		s += fmt.Sprintf("HTTP %d", e.HTTPStatus)
	}
	return s
}

// Validate checks a checkout before it is sent.
func (c Checkout) Validate() error {
	switch {
	case c.TranID == "":
		return fmt.Errorf("%w: TranID is required", ErrInvalid)
	case c.Amount <= 0:
		return fmt.Errorf("%w: Amount must be positive", ErrInvalid)
	case c.Currency != "" && c.Currency != "BDT":
		return fmt.Errorf("%w: currency %s (only BDT)", ErrInvalid, c.Currency)
	case c.ReturnURL == "":
		return fmt.Errorf("%w: ReturnURL is required", ErrInvalid)
	}
	return nil
}
