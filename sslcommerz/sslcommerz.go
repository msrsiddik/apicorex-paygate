// Package sslcommerz is a paygate.Provider for SSLCommerz (API v4): one
// merchant store, which can take cards, bKash, Nagad, Rocket and net banking
// behind one checkout page.
//
// Flow: Start opens a session (gwprocess/v4) and returns the gateway page.
// SSLCommerz posts an IPN to NotifyURL and sends the payer to ReturnURL with
// status=success|fail|cancel. Verify validates the val_id the callback
// carries (validationserverAPI) or, without one, asks by tran_id
// (merchantTransIDvalidationAPI). Query is the latter. Refunds go through
// the refund API on the bank_tran_id.
package sslcommerz

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/msrsiddik/apicorex-paygate"
	"github.com/msrsiddik/apicorex-paygate/internal/wire"
)

// Hosts.
const (
	LiveURL    = "https://securepay.sslcommerz.com"
	SandboxURL = "https://sandbox.sslcommerz.com"
)

const (
	pathSession  = "/gwprocess/v4/api.php"
	pathValidate = "/validator/api/validationserverAPI.php"
	pathQuery    = "/validator/api/merchantTransIDvalidationAPI.php"
)

// Config is one SSLCommerz store.
type Config struct {
	StoreID       string
	StorePassword string
	// Sandbox selects the sandbox host. Ignored when BaseURL is set.
	Sandbox bool
	// BaseURL overrides the host (a test server, sslcommerztest).
	BaseURL string
	// HTTPClient defaults to a 30-second client.
	HTTPClient wire.Doer

	// ProductCategory and ProductProfile describe what is sold, as the
	// session API requires. Defaults: "general" and "non-physical-goods".
	ProductCategory string
	ProductProfile  string
	// FallbackEmail is sent when the checkout has no payer email: the
	// session API requires one. Default "noreply@example.com".
	FallbackEmail string
	// City and Country of the payer, required by the session API.
	// Defaults: "Dhaka" and "Bangladesh".
	City, Country string
}

// Client is an SSLCommerz store. Safe for concurrent use.
type Client struct {
	cfg  Config
	base string
	http wire.Doer
}

// New returns a client for the store.
func New(cfg Config) (*Client, error) {
	if cfg.StoreID == "" || cfg.StorePassword == "" {
		return nil, fmt.Errorf("%w: sslcommerz: StoreID and StorePassword are required", paygate.ErrInvalid)
	}
	c := &Client{cfg: cfg, http: cfg.HTTPClient}
	switch {
	case cfg.BaseURL != "":
		c.base = wire.Base(cfg.BaseURL)
	case cfg.Sandbox:
		c.base = SandboxURL
	default:
		c.base = LiveURL
	}
	if c.http == nil {
		c.http = wire.DefaultClient()
	}
	def := func(p *string, v string) {
		if strings.TrimSpace(*p) == "" {
			*p = v
		}
	}
	def(&c.cfg.ProductCategory, "general")
	def(&c.cfg.ProductProfile, "non-physical-goods")
	def(&c.cfg.FallbackEmail, "noreply@example.com")
	def(&c.cfg.City, "Dhaka")
	def(&c.cfg.Country, "Bangladesh")
	return c, nil
}

var _ paygate.Provider = (*Client)(nil)

// Name is "sslcommerz".
func (c *Client) Name() string { return "sslcommerz" }

// MetadataKeys are the Checkout.Metadata keys SSLCommerz echoes back.
var MetadataKeys = []string{"value_a", "value_b", "value_c", "value_d"}

// Start opens a session. Started.GatewayRef is the session key.
func (c *Client) Start(ctx context.Context, co paygate.Checkout) (paygate.Started, error) {
	if err := co.Validate(); err != nil {
		return paygate.Started{}, err
	}
	notify := co.NotifyURL
	if notify == "" {
		notify = co.ReturnURL
	}
	f := url.Values{}
	f.Set("store_id", c.cfg.StoreID)
	f.Set("store_passwd", c.cfg.StorePassword)
	f.Set("total_amount", paygate.Taka(co.Amount))
	f.Set("currency", "BDT")
	f.Set("tran_id", co.TranID)
	f.Set("success_url", withParam(co.ReturnURL, "status", "success"))
	f.Set("fail_url", withParam(co.ReturnURL, "status", "fail"))
	f.Set("cancel_url", withParam(co.ReturnURL, "status", "cancel"))
	f.Set("ipn_url", notify)
	f.Set("shipping_method", "NO")
	f.Set("num_of_item", "1")
	f.Set("product_name", or(co.Description, "Payment"))
	f.Set("product_category", c.cfg.ProductCategory)
	f.Set("product_profile", c.cfg.ProductProfile)
	f.Set("cus_name", or(co.PayerName, "Customer"))
	f.Set("cus_email", or(co.PayerEmail, c.cfg.FallbackEmail))
	f.Set("cus_phone", or(co.PayerPhone, "N/A"))
	f.Set("cus_add1", "N/A")
	f.Set("cus_city", c.cfg.City)
	f.Set("cus_country", c.cfg.Country)
	for _, k := range MetadataKeys {
		if v := co.Metadata[k]; v != "" {
			f.Set(k, v)
		}
	}
	resp, err := wire.Form(ctx, c.http, c.base+pathSession, f)
	if err != nil {
		return paygate.Started{}, err
	}
	if !resp.OK() {
		return paygate.Started{}, &paygate.GatewayError{Gateway: c.Name(), HTTPStatus: resp.Status, Message: wire.Snippet(resp.Body)}
	}
	var out struct {
		Status         string `json:"status"`
		FailedReason   string `json:"failedreason"`
		SessionKey     string `json:"sessionkey"`
		GatewayPageURL string `json:"GatewayPageURL"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return paygate.Started{}, fmt.Errorf("sslcommerz: read session answer: %w", err)
	}
	if !strings.EqualFold(out.Status, "SUCCESS") || out.GatewayPageURL == "" {
		return paygate.Started{}, &paygate.GatewayError{Gateway: c.Name(), Code: out.Status, Message: out.FailedReason}
	}
	return paygate.Started{RedirectURL: out.GatewayPageURL, GatewayRef: out.SessionKey, Raw: resp.Body}, nil
}

// CallbackRef reads tran_id (and val_id, as GatewayTxn is not known yet).
func (c *Client) CallbackRef(v url.Values) paygate.Ref {
	return paygate.Ref{TranID: v.Get("tran_id"), GatewayRef: v.Get("sessionkey")}
}

// Verify validates the callback's val_id when it has one, else asks by
// tran_id. A val_id for another tran_id comes back as that tran_id, which
// Result.Check refuses.
func (c *Client) Verify(ctx context.Context, ref paygate.Ref, cb url.Values) (paygate.Result, error) {
	if valID := cb.Get("val_id"); valID != "" {
		r, err := c.Validate(ctx, valID)
		if err == nil && r.Status != paygate.StatusUnknown {
			return r, nil
		}
		// An unreadable or unknown val_id: ask by tran_id instead.
	}
	return c.Query(ctx, ref)
}

// validation is the gateway's account of one transaction.
type validation struct {
	Status      string `json:"status"`
	TranID      string `json:"tran_id"`
	ValID       string `json:"val_id"`
	Amount      string `json:"amount"`
	StoreAmount string `json:"store_amount"`
	Currency    string `json:"currency"`
	BankTranID  string `json:"bank_tran_id"`
	CardType    string `json:"card_type"`
	TranDate    string `json:"tran_date"`
	Error       string `json:"error"`
	RiskLevel   string `json:"risk_level"`
	RiskTitle   string `json:"risk_title"`
}

// Validate asks the validation API about a val_id.
func (c *Client) Validate(ctx context.Context, valID string) (paygate.Result, error) {
	q := url.Values{}
	q.Set("val_id", valID)
	q.Set("store_id", c.cfg.StoreID)
	q.Set("store_passwd", c.cfg.StorePassword)
	q.Set("v", "1")
	q.Set("format", "json")
	resp, err := wire.Do(ctx, c.http, http.MethodGet, c.base+pathValidate+"?"+q.Encode(), nil, nil)
	if err != nil {
		return paygate.Result{}, err
	}
	if !resp.OK() {
		return paygate.Result{}, &paygate.GatewayError{Gateway: c.Name(), HTTPStatus: resp.Status, Message: wire.Snippet(resp.Body)}
	}
	var v validation
	if err := json.Unmarshal(resp.Body, &v); err != nil {
		return paygate.Result{}, fmt.Errorf("sslcommerz: read validation: %w", err)
	}
	return v.result(resp.Body)
}

// Query asks by tran_id: the reconciler's call, and Verify's without a
// val_id. One tran_id can have several attempts (a payer retrying on the
// gateway's page); a success among them wins.
func (c *Client) Query(ctx context.Context, ref paygate.Ref) (paygate.Result, error) {
	if ref.TranID == "" {
		return paygate.Result{}, fmt.Errorf("%w: sslcommerz: Query needs the TranID", paygate.ErrInvalid)
	}
	q := url.Values{}
	q.Set("tran_id", ref.TranID)
	q.Set("store_id", c.cfg.StoreID)
	q.Set("store_passwd", c.cfg.StorePassword)
	q.Set("v", "1")
	q.Set("format", "json")
	resp, err := wire.Do(ctx, c.http, http.MethodGet, c.base+pathQuery+"?"+q.Encode(), nil, nil)
	if err != nil {
		return paygate.Result{}, err
	}
	if !resp.OK() {
		return paygate.Result{}, &paygate.GatewayError{Gateway: c.Name(), HTTPStatus: resp.Status, Message: wire.Snippet(resp.Body)}
	}
	var env struct {
		APIConnect string       `json:"APIConnect"`
		NoOfTrans  json.Number  `json:"no_of_trans_found"`
		Element    []validation `json:"element"`
	}
	if err := json.Unmarshal(resp.Body, &env); err != nil {
		return paygate.Result{}, fmt.Errorf("sslcommerz: read query: %w", err)
	}
	// The sandbox (and some live answers) return the one transaction flat,
	// with no "element" list.
	if len(env.Element) == 0 {
		var flat validation
		if err := json.Unmarshal(resp.Body, &flat); err == nil && flat.Status != "" {
			env.Element = []validation{flat}
		}
	}
	if len(env.Element) == 0 {
		return paygate.Result{Status: paygate.StatusUnknown, TranID: ref.TranID, Message: "no attempt recorded", Raw: resp.Body}, nil
	}
	best := env.Element[0]
	for _, e := range env.Element {
		if statusOf(e.Status) == paygate.StatusPaid {
			best = e
			break
		}
		if statusOf(e.Status) == paygate.StatusPending {
			best = e
		}
	}
	return best.result(resp.Body)
}

func statusOf(s string) paygate.Status {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "VALID", "VALIDATED":
		return paygate.StatusPaid
	case "PENDING":
		return paygate.StatusPending
	case "FAILED", "INVALID_TRANSACTION":
		return paygate.StatusFailed
	case "CANCELLED", "EXPIRED":
		return paygate.StatusCanceled
	default: // "", UNATTEMPTED
		return paygate.StatusUnknown
	}
}

var dhaka = time.FixedZone("Asia/Dhaka", 6*3600)

func (v validation) result(raw []byte) (paygate.Result, error) {
	r := paygate.Result{Status: statusOf(v.Status), TranID: v.TranID, Currency: strings.ToUpper(v.Currency),
		GatewayRef: v.ValID, GatewayTxn: v.BankTranID, Method: MethodOf(v.CardType), Raw: raw,
		Message: strings.TrimSpace(strings.Join([]string{v.Status, v.Error, v.RiskTitle}, " "))}
	if v.Amount != "" {
		amt, err := paygate.ParseTaka(v.Amount)
		if err != nil {
			return paygate.Result{}, fmt.Errorf("sslcommerz: %w", err)
		}
		r.Amount = amt
		if v.StoreAmount != "" {
			if store, err := paygate.ParseTaka(v.StoreAmount); err == nil && store <= amt {
				r.Fee = amt - store
			}
		}
	}
	if r.Status == paygate.StatusPaid && v.TranDate != "" {
		if t, err := time.ParseInLocation("2006-01-02 15:04:05", v.TranDate, dhaka); err == nil {
			r.PaidAt = t.UTC()
		}
	}
	return r, nil
}

// MethodOf names how the payer paid from SSLCommerz's card_type.
func MethodOf(cardType string) string {
	l := strings.ToLower(cardType)
	switch {
	case l == "":
		return ""
	case strings.Contains(l, "bkash"):
		return "bkash"
	case strings.Contains(l, "nagad"):
		return "nagad"
	case strings.Contains(l, "rocket"), strings.Contains(l, "dbbl mobile"):
		return "rocket"
	case strings.Contains(l, "upay"):
		return "upay"
	case strings.Contains(l, "internet bank"), strings.Contains(l, "ibank"):
		return "bank"
	default:
		return "card"
	}
}

// Refund asks for money back on a paid payment. Ref.GatewayTxn (the
// bank_tran_id) is required. Status is pending while SSLCommerz processes it;
// RefundStatus follows it up.
func (c *Client) Refund(ctx context.Context, rr paygate.RefundRequest) (paygate.RefundResult, error) {
	if rr.Ref.GatewayTxn == "" || rr.Amount <= 0 {
		return paygate.RefundResult{}, fmt.Errorf("%w: sslcommerz: Refund needs Ref.GatewayTxn (bank_tran_id) and an amount", paygate.ErrInvalid)
	}
	q := url.Values{}
	q.Set("bank_tran_id", rr.Ref.GatewayTxn)
	q.Set("refund_amount", paygate.Taka(rr.Amount))
	q.Set("refund_remarks", or(rr.Reason, "Refund"))
	if rr.RefundID != "" {
		q.Set("refe_id", rr.RefundID)
	}
	q.Set("store_id", c.cfg.StoreID)
	q.Set("store_passwd", c.cfg.StorePassword)
	q.Set("v", "1")
	q.Set("format", "json")
	return c.refundCall(ctx, q, rr.Amount, false)
}

// RefundStatus follows up a refund by its refund_ref_id.
func (c *Client) RefundStatus(ctx context.Context, refundRefID string) (paygate.RefundResult, error) {
	q := url.Values{}
	q.Set("refund_ref_id", refundRefID)
	q.Set("store_id", c.cfg.StoreID)
	q.Set("store_passwd", c.cfg.StorePassword)
	q.Set("v", "1")
	q.Set("format", "json")
	return c.refundCall(ctx, q, 0, true)
}

// refundCall: the initiate call's "success" means the request was taken, not
// that the money went back (pending); only the status query's "refunded" is.
func (c *Client) refundCall(ctx context.Context, q url.Values, amount int64, followUp bool) (paygate.RefundResult, error) {
	resp, err := wire.Do(ctx, c.http, http.MethodGet, c.base+pathQuery+"?"+q.Encode(), nil, nil)
	if err != nil {
		return paygate.RefundResult{}, err
	}
	if !resp.OK() {
		return paygate.RefundResult{}, &paygate.GatewayError{Gateway: c.Name(), HTTPStatus: resp.Status, Message: wire.Snippet(resp.Body)}
	}
	var out struct {
		APIConnect  string `json:"APIConnect"`
		RefundRefID string `json:"refund_ref_id"`
		Status      string `json:"status"`
		ErrorReason string `json:"errorReason"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return paygate.RefundResult{}, fmt.Errorf("sslcommerz: read refund answer: %w", err)
	}
	if out.APIConnect != "" && !strings.EqualFold(out.APIConnect, "DONE") {
		return paygate.RefundResult{}, &paygate.GatewayError{Gateway: c.Name(), Code: out.APIConnect, Message: out.ErrorReason}
	}
	r := paygate.RefundResult{GatewayRefundID: out.RefundRefID, Amount: amount, Message: out.ErrorReason, Raw: resp.Body}
	switch st := strings.ToLower(out.Status); {
	case st == "refunded":
		r.Status = paygate.StatusPaid
	case st == "processing", st == "initiated", st == "success" && !followUp:
		r.Status = paygate.StatusPending
	default: // failed, cancelled
		r.Status = paygate.StatusFailed
	}
	return r, nil
}

func or(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func withParam(u, k, v string) string {
	p, err := url.Parse(u)
	if err != nil {
		return u
	}
	q := p.Query()
	q.Set(k, v)
	p.RawQuery = q.Encode()
	return p.String()
}
