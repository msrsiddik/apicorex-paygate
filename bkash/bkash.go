// Package bkash is a paygate.Provider for bKash Tokenized Checkout
// (v1.2.0-beta), without an agreement: the payer enters their wallet number,
// OTP and PIN on bKash's page for each payment.
//
// Flow: Start grants (or reuses) a token and creates a payment
// (mode 0011); the payer goes to bkashURL. bKash sends the payer back to
// ReturnURL with ?paymentID=…&status=success|failure|cancel. There is no
// server-to-server notification: the money moves only when the merchant
// calls execute, which Verify does on a success callback. A payer who
// closes the tab after authorising leaves a payment nobody executed; Query
// (the reconciler's call) executes it while bKash still allows.
//
// bKash names the payment by its paymentID, not your TranID: keep
// Started.GatewayRef with the intent and find the intent by it in the
// callback (CallbackRef returns only GatewayRef).
package bkash

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/msrsiddik/apicorex-paygate"
	"github.com/msrsiddik/apicorex-paygate/internal/wire"
)

// Base URLs (v1.2.0-beta tokenized checkout).
const (
	LiveURL    = "https://tokenized.pay.bka.sh/v1.2.0-beta/tokenized/checkout"
	SandboxURL = "https://tokenized.sandbox.bka.sh/v1.2.0-beta/tokenized/checkout"
)

const (
	pathGrant   = "/token/grant"
	pathRefresh = "/token/refresh"
	pathCreate  = "/create"
	pathExecute = "/execute"
	pathStatus  = "/payment/status"
	pathRefund  = "/payment/refund"
)

// Status codes bKash answers with.
const (
	CodeOK              = "0000"
	CodeAlreadyComplete = "2062" // execute again on a completed payment
)

// Config is one bKash merchant.
type Config struct {
	AppKey, AppSecret  string
	Username, Password string
	// Sandbox selects the sandbox. Ignored when BaseURL is set.
	Sandbox bool
	// BaseURL overrides the base (through …/tokenized/checkout): a test
	// server (bkashtest), or a host bKash gave during onboarding.
	BaseURL string
	// HTTPClient defaults to a 30-second client.
	HTTPClient wire.Doer
	// Now is the clock for token expiry; nil is time.Now.
	Now func() time.Time
}

// Client is a bKash merchant. Safe for concurrent use; it keeps one token
// and refreshes it before it expires.
type Client struct {
	cfg  Config
	base string
	http wire.Doer

	mu      sync.Mutex
	token   string
	refresh string
	expires time.Time
}

// New returns a client for the merchant.
func New(cfg Config) (*Client, error) {
	if cfg.AppKey == "" || cfg.AppSecret == "" || cfg.Username == "" || cfg.Password == "" {
		return nil, fmt.Errorf("%w: bkash: AppKey, AppSecret, Username and Password are required", paygate.ErrInvalid)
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
	return c, nil
}

var _ paygate.Provider = (*Client)(nil)

// Name is "bkash".
func (c *Client) Name() string { return "bkash" }

func (c *Client) now() time.Time {
	if c.cfg.Now != nil {
		return c.cfg.Now()
	}
	return time.Now()
}

// reply is the fields every answer may carry: two generations of error keys.
type reply struct {
	StatusCode    string `json:"statusCode"`
	StatusMessage string `json:"statusMessage"`
	ErrorCode     string `json:"errorCode"`
	ErrorMessage  string `json:"errorMessage"`
	Message       string `json:"message"`
}

func (r reply) code() string {
	if r.StatusCode != "" {
		return r.StatusCode
	}
	return r.ErrorCode
}

func (r reply) msg() string {
	for _, m := range []string{r.StatusMessage, r.ErrorMessage, r.Message} {
		if m != "" {
			return m
		}
	}
	return ""
}

// tokenLeeway: a token is renewed this long before bKash says it expires.
const tokenLeeway = 5 * time.Minute

// Token returns a valid id_token, granting or refreshing as needed.
func (c *Client) Token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && c.now().Before(c.expires.Add(-tokenLeeway)) {
		return c.token, nil
	}
	if c.refresh != "" {
		if err := c.tokenCall(ctx, pathRefresh, map[string]string{"app_key": c.cfg.AppKey,
			"app_secret": c.cfg.AppSecret, "refresh_token": c.refresh}); err == nil {
			return c.token, nil
		}
		// A refused refresh (expired refresh token): grant afresh.
	}
	if err := c.tokenCall(ctx, pathGrant, map[string]string{"app_key": c.cfg.AppKey, "app_secret": c.cfg.AppSecret}); err != nil {
		return "", err
	}
	return c.token, nil
}

func (c *Client) tokenCall(ctx context.Context, path string, body map[string]string) error {
	h := http.Header{}
	h.Set("username", c.cfg.Username)
	h.Set("password", c.cfg.Password)
	resp, err := wire.JSON(ctx, c.http, http.MethodPost, c.base+path, h, body)
	if err != nil {
		return err
	}
	var out struct {
		reply
		IDToken      string      `json:"id_token"`
		RefreshToken string      `json:"refresh_token"`
		ExpiresIn    json.Number `json:"expires_in"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil || out.IDToken == "" {
		if err == nil && (out.code() != "" || out.msg() != "") {
			return &paygate.GatewayError{Gateway: c.Name(), Code: out.code(), Message: out.msg(), HTTPStatus: nonOK(resp)}
		}
		return &paygate.GatewayError{Gateway: c.Name(), Message: "token: " + wire.Snippet(resp.Body), HTTPStatus: nonOK(resp)}
	}
	secs, _ := out.ExpiresIn.Int64()
	if secs <= 0 {
		secs = 3600
	}
	c.token, c.expires = out.IDToken, c.now().Add(time.Duration(secs)*time.Second)
	if out.RefreshToken != "" {
		c.refresh = out.RefreshToken
	}
	return nil
}

func nonOK(r wire.Response) int {
	if r.OK() {
		return 0
	}
	return r.Status
}

// call posts an authorised request and decodes the answer into out. A 401
// drops the token and retries once.
func (c *Client) call(ctx context.Context, path string, body, out any) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		tok, err := c.Token(ctx)
		if err != nil {
			return nil, err
		}
		h := http.Header{}
		h.Set("Authorization", tok)
		h.Set("X-APP-Key", c.cfg.AppKey)
		resp, err := wire.JSON(ctx, c.http, http.MethodPost, c.base+path, h, body)
		if err != nil {
			return nil, err
		}
		if resp.Status == http.StatusUnauthorized && attempt == 0 {
			c.mu.Lock()
			if c.token == tok {
				c.token = ""
			}
			c.mu.Unlock()
			continue
		}
		if err := json.Unmarshal(resp.Body, out); err != nil {
			return resp.Body, &paygate.GatewayError{Gateway: c.Name(), Message: wire.Snippet(resp.Body), HTTPStatus: nonOK(resp)}
		}
		return resp.Body, nil
	}
}

// Start creates a payment. Started.GatewayRef is the paymentID.
func (c *Client) Start(ctx context.Context, co paygate.Checkout) (paygate.Started, error) {
	if err := co.Validate(); err != nil {
		return paygate.Started{}, err
	}
	payer := co.PayerPhone
	if payer == "" {
		payer = co.TranID
	}
	var out struct {
		reply
		PaymentID string `json:"paymentID"`
		BkashURL  string `json:"bkashURL"`
	}
	raw, err := c.call(ctx, pathCreate, map[string]string{
		"mode": "0011", "payerReference": payer, "callbackURL": co.ReturnURL,
		"amount": paygate.Taka(co.Amount), "currency": "BDT", "intent": "sale",
		"merchantInvoiceNumber": co.TranID,
	}, &out)
	if err != nil {
		return paygate.Started{}, err
	}
	if out.code() != CodeOK || out.PaymentID == "" || out.BkashURL == "" {
		return paygate.Started{}, &paygate.GatewayError{Gateway: c.Name(), Code: out.code(), Message: out.msg()}
	}
	return paygate.Started{RedirectURL: out.BkashURL, GatewayRef: out.PaymentID, Raw: raw}, nil
}

// CallbackRef reads the paymentID: find the intent by GatewayRef.
func (c *Client) CallbackRef(v url.Values) paygate.Ref {
	return paygate.Ref{GatewayRef: v.Get("paymentID")}
}

// payment is a payment's state in execute and query answers.
type payment struct {
	reply
	PaymentID             string `json:"paymentID"`
	TrxID                 string `json:"trxID"`
	TransactionStatus     string `json:"transactionStatus"`
	Amount                string `json:"amount"`
	Currency              string `json:"currency"`
	MerchantInvoiceNumber string `json:"merchantInvoiceNumber"`
	MerchantInvoice       string `json:"merchantInvoice"`
	PaymentExecuteTime    string `json:"paymentExecuteTime"`
	CustomerMsisdn        string `json:"customerMsisdn"`
	PayerAccount          string `json:"payerAccount"`
}

// Verify finishes a payment from its callback: on success it executes (the
// call that moves the money), otherwise it confirms with bKash what
// happened. Whatever execute answers short of "completed", bKash is asked.
func (c *Client) Verify(ctx context.Context, ref paygate.Ref, cb url.Values) (paygate.Result, error) {
	id := ref.GatewayRef
	if id == "" {
		id = cb.Get("paymentID")
	}
	if id == "" {
		return paygate.Result{}, fmt.Errorf("%w: bkash: Verify needs the paymentID", paygate.ErrInvalid)
	}
	switch strings.ToLower(cb.Get("status")) {
	case "cancel", "failure":
		r, err := c.status(ctx, id)
		if err != nil {
			return r, err
		}
		// Not executed, so not paid: bKash still says "Initiated" for it.
		if r.Status != paygate.StatusPaid && !r.Status.Final() {
			if strings.EqualFold(cb.Get("status"), "cancel") {
				r.Status = paygate.StatusCanceled
			} else {
				r.Status = paygate.StatusFailed
			}
		}
		return r, nil
	}
	if r, ok := c.execute(ctx, id); ok {
		return r, nil
	}
	return c.status(ctx, id)
}

// execute runs execute; ok only for a completed payment.
func (c *Client) execute(ctx context.Context, id string) (paygate.Result, bool) {
	var p payment
	raw, err := c.call(ctx, pathExecute, map[string]string{"paymentID": id}, &p)
	if err != nil || p.code() != CodeOK || !strings.EqualFold(p.TransactionStatus, "Completed") {
		return paygate.Result{}, false
	}
	r, err := p.result(raw)
	return r, err == nil
}

// Query is the reconciler's call. A payment still "Initiated" is executed
// once — the payer may have authorised it and closed the tab — and asked
// about again.
func (c *Client) Query(ctx context.Context, ref paygate.Ref) (paygate.Result, error) {
	if ref.GatewayRef == "" {
		return paygate.Result{}, fmt.Errorf("%w: bkash: Query needs the paymentID (GatewayRef)", paygate.ErrInvalid)
	}
	r, err := c.status(ctx, ref.GatewayRef)
	if err != nil || r.Status != paygate.StatusPending || !strings.EqualFold(r.Message, "Initiated") {
		return r, err
	}
	if done, ok := c.execute(ctx, ref.GatewayRef); ok {
		return done, nil
	}
	return r, nil
}

func (c *Client) status(ctx context.Context, id string) (paygate.Result, error) {
	var p payment
	raw, err := c.call(ctx, pathStatus, map[string]string{"paymentID": id}, &p)
	if err != nil {
		return paygate.Result{}, err
	}
	if p.code() != CodeOK && p.TransactionStatus == "" {
		// bKash has no such payment, or refused to say.
		return paygate.Result{Status: paygate.StatusUnknown, GatewayRef: id, Message: strings.TrimSpace(p.code() + " " + p.msg()), Raw: raw}, nil
	}
	return p.result(raw)
}

var dhaka = time.FixedZone("Asia/Dhaka", 6*3600)

func (p payment) result(raw []byte) (paygate.Result, error) {
	r := paygate.Result{TranID: firstOf(p.MerchantInvoiceNumber, p.MerchantInvoice), Currency: strings.ToUpper(p.Currency),
		GatewayRef: p.PaymentID, Method: "bkash", Message: p.TransactionStatus, Raw: raw}
	switch strings.ToLower(p.TransactionStatus) {
	case "completed":
		r.Status, r.GatewayTxn = paygate.StatusPaid, p.TrxID
		r.PaidAt = parseTime(p.PaymentExecuteTime)
	case "initiated", "authorized", "pending authorized", "pending":
		r.Status = paygate.StatusPending
	case "cancelled", "canceled", "expired":
		r.Status = paygate.StatusCanceled
	case "failed", "declined":
		r.Status = paygate.StatusFailed
	default:
		r.Status = paygate.StatusUnknown
	}
	if p.Amount != "" {
		amt, err := paygate.ParseTaka(p.Amount)
		if err != nil {
			return paygate.Result{}, fmt.Errorf("bkash: %w", err)
		}
		r.Amount = amt
	}
	return r, nil
}

// parseTime reads bKash's "2026-12-23T10:00:00:123 GMT+0600"; zero if not.
func parseTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	// The milliseconds after a colon are no Go layout: seconds are enough.
	const layout = "2006-01-02T15:04:05"
	if len(s) < len(layout) {
		return time.Time{}
	}
	t, err := time.ParseInLocation(layout, s[:len(layout)], dhaka)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func firstOf(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

type refundReply struct {
	reply
	OriginalTrxID     string `json:"originalTrxID"`
	RefundTrxID       string `json:"refundTrxID"`
	TransactionStatus string `json:"transactionStatus"`
	Amount            string `json:"amount"`
}

// Refund returns money on a completed payment. Ref.GatewayRef (paymentID)
// and Ref.GatewayTxn (trxID) are required. RefundID goes as the SKU.
func (c *Client) Refund(ctx context.Context, rr paygate.RefundRequest) (paygate.RefundResult, error) {
	if rr.Ref.GatewayRef == "" || rr.Ref.GatewayTxn == "" || rr.Amount <= 0 {
		return paygate.RefundResult{}, fmt.Errorf("%w: bkash: Refund needs the paymentID, the trxID and an amount", paygate.ErrInvalid)
	}
	sku := firstOf(rr.RefundID, "refund")
	var out refundReply
	raw, err := c.call(ctx, pathRefund, map[string]string{"paymentID": rr.Ref.GatewayRef, "trxID": rr.Ref.GatewayTxn,
		"amount": paygate.Taka(rr.Amount), "sku": sku, "reason": firstOf(rr.Reason, "Refund")}, &out)
	if err != nil {
		return paygate.RefundResult{}, err
	}
	return out.result(raw, rr.Amount), nil
}

// RefundStatus asks about the refunds on a payment.
func (c *Client) RefundStatus(ctx context.Context, ref paygate.Ref) (paygate.RefundResult, error) {
	var out refundReply
	raw, err := c.call(ctx, pathRefund, map[string]string{"paymentID": ref.GatewayRef, "trxID": ref.GatewayTxn}, &out)
	if err != nil {
		return paygate.RefundResult{}, err
	}
	return out.result(raw, 0), nil
}

func (o refundReply) result(raw []byte, amount int64) paygate.RefundResult {
	r := paygate.RefundResult{GatewayRefundID: o.RefundTrxID, Amount: amount, Message: firstOf(o.msg(), o.TransactionStatus), Raw: raw}
	if a, err := paygate.ParseTaka(o.Amount); err == nil {
		r.Amount = a
	}
	switch {
	case strings.EqualFold(o.TransactionStatus, "Completed"):
		r.Status = paygate.StatusPaid
	case o.code() != "" && o.code() != CodeOK:
		r.Status = paygate.StatusFailed
	default:
		r.Status = paygate.StatusPending
	}
	return r
}
