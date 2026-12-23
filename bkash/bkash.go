// Package bkash is a paygate.Provider for bKash Tokenized Checkout v2,
// without an agreement: the payer enters their wallet number, OTP and PIN on
// bKash's page for each payment.
//
// Checked against https://developer.bka.sh/docs (the v2 "Tokenized Without
// Agreement", Query Payment and Refund pages); see docs/verification.md in
// this module for what was checked and what is still unconfirmed.
//
// Flow: Start grants (or reuses) a token and creates a payment; the payer
// goes to bkashURL. bKash sends the payer back to ReturnURL with
// ?paymentID=…&status=success|failure|cancel. There is no server-to-server
// notification: the money moves only when the merchant calls execute, which
// Verify does on a success callback. A payer who closes the tab after the
// PIN leaves a payment nobody executed; Query (the reconciler's call)
// executes it, but only when bKash says the payer finished verification —
// a paymentId can be executed once, whatever the result, so executing one
// the payer is still working on would kill it.
//
// bKash names the payment by its paymentId, not your TranID: keep
// Started.GatewayRef with the intent and find the intent by it in the
// callback (CallbackRef returns only GatewayRef).
//
// Token calls (grant and refresh together) are limited to two an hour; a
// third blocks the app for an hour. One Client keeps one token for its
// life, so build one per merchant and keep it: a process that builds a
// fresh Client per request, or restarts often, will hit the limit.
package bkash

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/msrsiddik/apicorex-paygate"
	"github.com/msrsiddik/apicorex-paygate/internal/wire"
)

// Base URLs (v2 tokenized checkout). The sandbox URL is from bKash's API
// pages; the live one follows their "<service>.pay.bka.sh" rule — use the
// host bKash gives at onboarding (Config.BaseURL) if it differs.
const (
	LiveURL    = "https://tokenized.pay.bka.sh/v2/tokenized-checkout"
	SandboxURL = "https://tokenized.sandbox.bka.sh/v2/tokenized-checkout"
)

const (
	pathGrant        = "/auth/grant-token"
	pathRefresh      = "/auth/refresh-token"
	pathCreate       = "/payment/create"
	pathExecute      = "/payment/execute"
	pathQuery        = "/query/payment"
	pathRefund       = "/refund/payment/transaction"
	pathRefundStatus = "/refund/payment/status"
)

// Codes bKash answers with (externalCode, or statusCode on token calls).
const (
	CodeOK                = "0000"
	CodeInvalidPaymentID  = "2002"
	CodeInvalidState      = "2056"
	CodeAlreadyComplete   = "2062" // execute again on a completed payment
	CodeExecutionComplete = "2117"
)

// Limits from bKash's pages.
const (
	// MaxRefLen is the longest payerReference, merchantInvoiceNumber, SKU
	// or refund reason bKash takes.
	MaxRefLen = 255
	// MaxRefunds is how many (partial) refunds one payment takes.
	MaxRefunds = 10
)

// Config is one bKash merchant.
type Config struct {
	AppKey, AppSecret  string
	Username, Password string
	// Sandbox selects the sandbox. Ignored when BaseURL is set.
	Sandbox bool
	// BaseURL overrides the base (through …/v2/tokenized-checkout): a test
	// server (bkashtest), or a host bKash gave during onboarding.
	BaseURL string
	// HTTPClient defaults to a 30-second client (bKash's own timeout).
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

	mu        sync.Mutex
	token     string
	refresh   string
	expires   time.Time
	lastToken time.Time // last grant or refresh call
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

// reply is the status fields an answer may carry. v2 payment calls answer
// errors with externalCode/errorMessageEn and successes with neither; token
// calls answer statusCode/statusMessage. The older errorCode/errorMessage
// pair is read too.
type reply struct {
	ExternalCode   string `json:"externalCode"`
	ErrorMessageEn string `json:"errorMessageEn"`
	InternalCode   string `json:"internalCode"`
	StatusCode     string `json:"statusCode"`
	StatusMessage  string `json:"statusMessage"`
	ErrorCode      string `json:"errorCode"`
	ErrorMessage   string `json:"errorMessage"`
	Message        string `json:"message"`
}

func (r reply) code() string { return firstOf(r.ExternalCode, r.StatusCode, r.ErrorCode) }

func (r reply) msg() string {
	return firstOf(r.ErrorMessageEn, r.StatusMessage, r.ErrorMessage, r.Message, r.InternalCode)
}

// failed: the answer carries an error code.
func (r reply) failed() bool { c := r.code(); return c != "" && c != CodeOK }

func (c *Client) gatewayError(r reply, status int) *paygate.GatewayError {
	return &paygate.GatewayError{Gateway: c.Name(), Code: r.code(), Message: r.msg(), HTTPStatus: status}
}

// tokenLeeway: a token is renewed this long before bKash says it expires
// (bKash asks for the 50th–55th minute of the hour).
const tokenLeeway = 5 * time.Minute

// tokenCooldown: a 401 renews the token only if no token call was made this
// recently, so a run of 401s cannot spend the two-an-hour allowance.
const tokenCooldown = 10 * time.Minute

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
		c.refresh = ""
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
	c.lastToken = c.now()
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
	if err := decode(resp.Body, &out); err != nil || out.IDToken == "" {
		if err == nil && (out.code() != "" || out.msg() != "") {
			return c.gatewayError(out.reply, nonOK(resp))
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

// decode reads an answer. bKash's sandbox has been seen answering a raw
// line break inside a JSON string ("…issued by the Admin.\n"), which is not
// JSON: control characters are blanked and the body read again.
func decode(body []byte, out any) error {
	err := json.Unmarshal(body, out)
	var syn *json.SyntaxError
	if err == nil || !errors.As(err, &syn) {
		return err
	}
	clean := bytes.Map(func(r rune) rune {
		if r < 0x20 {
			return ' '
		}
		return r
	}, body)
	return json.Unmarshal(clean, out)
}

func nonOK(r wire.Response) int {
	if r.OK() {
		return 0
	}
	return r.Status
}

// call posts an authorised request and decodes the answer into out. A 401
// drops the token and retries once, unless the token was renewed within
// tokenCooldown.
func (c *Client) call(ctx context.Context, path string, body, out any) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		tok, err := c.Token(ctx)
		if err != nil {
			return nil, err
		}
		h := http.Header{}
		// bKash's samples send the bare id_token (no "Bearer ").
		h.Set("Authorization", tok)
		h.Set("X-App-Key", c.cfg.AppKey)
		resp, err := wire.JSON(ctx, c.http, http.MethodPost, c.base+path, h, body)
		if err != nil {
			return nil, err
		}
		if resp.Status == http.StatusUnauthorized && attempt == 0 {
			c.mu.Lock()
			renew := c.token == tok && c.now().Sub(c.lastToken) >= tokenCooldown
			if renew {
				c.token = ""
			}
			c.mu.Unlock()
			if renew {
				continue
			}
		}
		if err := decode(resp.Body, out); err != nil {
			return resp.Body, &paygate.GatewayError{Gateway: c.Name(), Message: wire.Snippet(resp.Body), HTTPStatus: nonOK(resp)}
		}
		if resp.Status == http.StatusUnauthorized {
			return resp.Body, &paygate.GatewayError{Gateway: c.Name(), Message: "unauthorized: " + wire.Snippet(resp.Body), HTTPStatus: resp.Status}
		}
		return resp.Body, nil
	}
}

// Start creates a payment. Started.GatewayRef is the paymentId.
func (c *Client) Start(ctx context.Context, co paygate.Checkout) (paygate.Started, error) {
	if err := co.Validate(); err != nil {
		return paygate.Started{}, err
	}
	payer := firstOf(co.PayerPhone, co.TranID)
	if len(payer) > MaxRefLen || len(co.TranID) > MaxRefLen || strings.ContainsAny(payer+co.TranID, "<>&") {
		return paygate.Started{}, fmt.Errorf("%w: bkash: payer reference and TranID: at most %d characters, no < > &", paygate.ErrInvalid, MaxRefLen)
	}
	var out struct {
		reply
		PaymentID string `json:"paymentId"`
		BkashURL  string `json:"bkashURL"`
	}
	raw, err := c.call(ctx, pathCreate, map[string]string{
		"payerReference": payer, "callbackURL": co.ReturnURL,
		"amount": paygate.Taka(co.Amount), "currency": "BDT", "intent": "sale",
		"merchantInvoiceNumber": co.TranID,
	}, &out)
	if err != nil {
		return paygate.Started{}, err
	}
	if out.failed() || out.PaymentID == "" || out.BkashURL == "" {
		return paygate.Started{}, c.gatewayError(out.reply, 0)
	}
	return paygate.Started{RedirectURL: out.BkashURL, GatewayRef: out.PaymentID, Raw: raw}, nil
}

// CallbackRef reads the paymentID: find the intent by GatewayRef.
func (c *Client) CallbackRef(v url.Values) paygate.Ref {
	return paygate.Ref{GatewayRef: firstOf(v.Get("paymentID"), v.Get("paymentId"))}
}

// payment is a payment's state in execute and query answers. JSON names
// match case-insensitively, so the older paymentID/trxID spelling reads too.
type payment struct {
	reply
	PaymentID             string `json:"paymentId"`
	TrxID                 string `json:"trxId"`
	TransactionStatus     string `json:"transactionStatus"`
	VerificationStatus    string `json:"verificationStatus"`
	Amount                string `json:"amount"`
	Currency              string `json:"currency"`
	MerchantInvoiceNumber string `json:"merchantInvoiceNumber"`
	MerchantInvoice       string `json:"merchantInvoice"`
	PaymentExecuteTime    string `json:"paymentExecuteTime"`
	PayerAccount          string `json:"payerAccount"`
}

func (p payment) initiated() bool { return strings.EqualFold(p.TransactionStatus, "Initiated") }

// verified: bKash says the payer finished wallet, OTP and PIN.
func (p payment) verified() bool { return strings.EqualFold(p.VerificationStatus, "Complete") }

// unverified: bKash says the payer did not (yet) finish.
func (p payment) unverified() bool { return strings.EqualFold(p.VerificationStatus, "Incomplete") }

// Verify finishes a payment from its callback. On success it asks bKash
// first and executes (the call that moves the money) only a payment still
// Initiated whose payer is not reported unverified, so a forged success
// URL cannot spend the payment's one execute. On cancel or failure it only
// asks.
func (c *Client) Verify(ctx context.Context, ref paygate.Ref, cb url.Values) (paygate.Result, error) {
	id := firstOf(ref.GatewayRef, cb.Get("paymentID"), cb.Get("paymentId"))
	if id == "" {
		return paygate.Result{}, fmt.Errorf("%w: bkash: Verify needs the paymentID", paygate.ErrInvalid)
	}
	p, r, err := c.query(ctx, id)
	if err != nil {
		return r, err
	}
	switch strings.ToLower(cb.Get("status")) {
	case "cancel", "failure":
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
	if !p.initiated() || p.unverified() {
		return r, nil
	}
	if done, ok := c.execute(ctx, id); ok {
		return done, nil
	}
	_, r, err = c.query(ctx, id)
	return r, err
}

// execute runs execute; ok only for a completed payment.
func (c *Client) execute(ctx context.Context, id string) (paygate.Result, bool) {
	var p payment
	raw, err := c.call(ctx, pathExecute, map[string]string{"paymentId": id}, &p)
	if err != nil || p.failed() || !strings.EqualFold(p.TransactionStatus, "Completed") {
		return paygate.Result{}, false
	}
	r, err := p.result(raw)
	return r, err == nil
}

// Query is the reconciler's call. A payment still Initiated whose payer
// bKash reports verified (they entered the PIN and closed the tab) is
// executed once and asked about again; one without that report is left
// alone — executing it would spend its only execute.
func (c *Client) Query(ctx context.Context, ref paygate.Ref) (paygate.Result, error) {
	if ref.GatewayRef == "" {
		return paygate.Result{}, fmt.Errorf("%w: bkash: Query needs the paymentId (GatewayRef)", paygate.ErrInvalid)
	}
	p, r, err := c.query(ctx, ref.GatewayRef)
	if err != nil || !p.initiated() || !p.verified() {
		return r, err
	}
	if done, ok := c.execute(ctx, ref.GatewayRef); ok {
		return done, nil
	}
	_, r, err = c.query(ctx, ref.GatewayRef)
	return r, err
}

func (c *Client) query(ctx context.Context, id string) (payment, paygate.Result, error) {
	var p payment
	raw, err := c.call(ctx, pathQuery, map[string]string{"paymentId": id}, &p)
	if err != nil {
		return p, paygate.Result{}, err
	}
	if p.failed() || p.TransactionStatus == "" {
		// bKash has no such payment, or refused to say.
		return p, paygate.Result{Status: paygate.StatusUnknown, GatewayRef: id, Message: strings.TrimSpace(p.code() + " " + p.msg()), Raw: raw}, nil
	}
	r, err := p.result(raw)
	return p, r, err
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
	// The milliseconds come after a colon, which no Go layout reads.
	const layout = "2006-01-02T15:04:05"
	if len(s) < len(layout) {
		return time.Time{}
	}
	t, err := time.ParseInLocation(layout, s[:len(layout)], dhaka)
	if err != nil {
		return time.Time{}
	}
	if rest := s[len(layout):]; len(rest) >= 4 && rest[0] == ':' {
		if ms, err := strconv.Atoi(rest[1:4]); err == nil {
			t = t.Add(time.Duration(ms) * time.Millisecond)
		}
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

// refundEntry is one refund in refund and refund-status answers.
type refundEntry struct {
	RefundTrxID             string `json:"refundTrxId"`
	RefundTransactionStatus string `json:"refundTransactionStatus"`
	RefundAmount            string `json:"refundAmount"`
	CompletedTime           string `json:"completedTime"`
}

func (e refundEntry) result(raw []byte, amount int64) paygate.RefundResult {
	r := paygate.RefundResult{GatewayRefundID: e.RefundTrxID, Amount: amount, Message: e.RefundTransactionStatus, Raw: raw}
	if a, err := paygate.ParseTaka(e.RefundAmount); err == nil && e.RefundAmount != "" {
		r.Amount = a
	}
	// bKash: "Any status other than Completed will be considered a failed
	// transaction."
	if strings.EqualFold(e.RefundTransactionStatus, "Completed") {
		r.Status = paygate.StatusPaid
	} else {
		r.Status = paygate.StatusFailed
	}
	return r
}

// Refund returns money on a completed payment: Ref.GatewayRef (paymentId)
// and Ref.GatewayTxn (trxId) are required. RefundID goes as the SKU, which
// bKash requires. bKash takes up to ten partial refunds within 60 days, up
// to the payment's maxRefundableAmount, and refuses the same refund twice
// within ten minutes. A refusal is StatusFailed with bKash's code and
// message; when the call itself fails (timeout), ask Refunds before trying
// again.
func (c *Client) Refund(ctx context.Context, rr paygate.RefundRequest) (paygate.RefundResult, error) {
	if rr.Ref.GatewayRef == "" || rr.Ref.GatewayTxn == "" || rr.Amount <= 0 {
		return paygate.RefundResult{}, fmt.Errorf("%w: bkash: Refund needs the paymentId, the trxId and an amount", paygate.ErrInvalid)
	}
	sku, reason := firstOf(rr.RefundID, "refund"), firstOf(rr.Reason, "Refund")
	if len(sku) > MaxRefLen || len(reason) > MaxRefLen {
		return paygate.RefundResult{}, fmt.Errorf("%w: bkash: RefundID and Reason: at most %d characters", paygate.ErrInvalid, MaxRefLen)
	}
	var out struct {
		reply
		refundEntry
		OriginalTrxID string `json:"originalTrxId"`
	}
	raw, err := c.call(ctx, pathRefund, map[string]string{"paymentId": rr.Ref.GatewayRef, "trxId": rr.Ref.GatewayTxn,
		"refundAmount": paygate.Taka(rr.Amount), "sku": sku, "reason": reason}, &out)
	if err != nil {
		return paygate.RefundResult{}, err
	}
	if out.failed() {
		return paygate.RefundResult{Status: paygate.StatusFailed, Amount: rr.Amount,
			Message: strings.TrimSpace(out.code() + " " + out.msg()), Raw: raw}, nil
	}
	return out.refundEntry.result(raw, rr.Amount), nil
}

// Refunds lists the refunds made on a payment, oldest first. A payment
// with none is an empty list or a GatewayError, as bKash answers.
func (c *Client) Refunds(ctx context.Context, ref paygate.Ref) ([]paygate.RefundResult, error) {
	if ref.GatewayRef == "" || ref.GatewayTxn == "" {
		return nil, fmt.Errorf("%w: bkash: Refunds needs the paymentId and the trxId", paygate.ErrInvalid)
	}
	var out struct {
		reply
		OriginalTrxID      string        `json:"originalTrxId"`
		RefundTransactions []refundEntry `json:"refundTransactions"`
	}
	raw, err := c.call(ctx, pathRefundStatus, map[string]string{"paymentId": ref.GatewayRef, "trxId": ref.GatewayTxn}, &out)
	if err != nil {
		return nil, err
	}
	if out.failed() {
		return nil, c.gatewayError(out.reply, 0)
	}
	// bKash's samples list them newest first and oldest first: sort.
	sort.SliceStable(out.RefundTransactions, func(i, j int) bool {
		return parseTime(out.RefundTransactions[i].CompletedTime).Before(parseTime(out.RefundTransactions[j].CompletedTime))
	})
	list := make([]paygate.RefundResult, 0, len(out.RefundTransactions))
	for _, e := range out.RefundTransactions {
		list = append(list, e.result(raw, 0))
	}
	return list, nil
}
