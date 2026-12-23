// Package bkashtest is a fake bKash Tokenized Checkout v2 for tests: token
// grant and refresh, create, execute, query payment, refund and refund
// status, in memory, behind an httptest.Server. Point bkash.Config.BaseURL
// at Server.URL, then play the payer with Authorize, Fail or Cancel and
// follow the returned callback as bKash would send the payer back.
//
// It follows bKash's v2 pages: errors are {internalCode, externalCode,
// errorMessageEn}, a paymentId takes one execute whatever the result, and a
// cancelled or failed payment stays "Initiated" with verificationStatus
// "Incomplete". Tests should look at statuses rather than codes.
package bkashtest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Payment states as bKash reports them in transactionStatus.
const (
	Initiated = "Initiated"
	Completed = "Completed"
	Expired   = "Expired"
)

// Payment is one payment the fake holds.
type Payment struct {
	PaymentID, Invoice, Payer, CallbackURL string
	Amount                                 string // taka, as sent
	Currency, Intent                       string
	Status                                 string // transactionStatus
	Authorized                             bool   // the payer entered OTP and PIN
	ExecuteTried                           bool   // execute was called (once only)
	TrxID                                  string
	Executed                               time.Time
	Refunds                                []Refund
}

// Refund is one refund the fake made.
type Refund struct {
	RefundTrxID, Amount, SKU, Reason string
	At                               time.Time
}

// Callback is where bKash sends the payer back: GET URL.
type Callback struct {
	URL   string
	Query url.Values
}

// Server is the fake.
type Server struct {
	*httptest.Server
	AppKey, AppSecret, Username, Password string

	mu       sync.Mutex
	payments map[string]*Payment // by paymentId
	tokens   map[string]bool     // live id_tokens
	refresh  map[string]bool     // live refresh tokens
	seq      int
	// Calls counts requests by path (after the /v2/tokenized-checkout base).
	Calls map[string]int
	// Auth is the last Authorization header a payment call carried.
	Auth string
}

// New starts a fake with the given merchant credentials; closed with the
// test.
func New(t testing.TB, appKey, appSecret, username, password string) *Server {
	s := &Server{AppKey: appKey, AppSecret: appSecret, Username: username, Password: password,
		payments: map[string]*Payment{}, tokens: map[string]bool{}, refresh: map[string]bool{}, Calls: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *Server) next(prefix string) string {
	s.seq++
	return fmt.Sprintf("%s%08d", prefix, s.seq)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// fail answers a v2 error.
func fail(w http.ResponseWriter, code, internal, msg string) {
	writeJSON(w, http.StatusOK, map[string]any{"internalCode": internal, "externalCode": code,
		"errorMessageEn": msg, "errorMessageBn": nil})
}

// local is bKash's "2026-09-20T14:47:02:555": milliseconds after a colon.
func local(t time.Time) string {
	s := t.In(time.FixedZone("BDT", 6*3600)).Format("2006-01-02T15:04:05.000")
	return s[:19] + ":" + s[20:]
}

func stamp(t time.Time) string { return local(t) + " GMT+0600" }

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Calls[r.URL.Path]++
	if r.Method == http.MethodGet && r.URL.Path == "/pay" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, "<!doctype html><title>bKash</title><p>fake bKash payment %s</p>", r.URL.Query().Get("paymentId"))
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	var body map[string]string
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fail(w, "2025", "invalid_request_body", "Invalid request body")
		return
	}
	switch r.URL.Path {
	case "/auth/grant-token", "/auth/refresh-token":
		s.token(w, r, body)
		return
	}
	s.Auth = r.Header.Get("Authorization")
	tok := strings.TrimPrefix(s.Auth, "Bearer ")
	if !s.tokens[tok] || r.Header.Get("X-App-Key") != s.AppKey {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Unauthorized"})
		return
	}
	switch r.URL.Path {
	case "/payment/create":
		s.create(w, body)
	case "/payment/execute":
		s.execute(w, body)
	case "/query/payment":
		s.query(w, body)
	case "/refund/payment/transaction":
		s.refund(w, body)
	case "/refund/payment/status":
		s.refundStatus(w, body)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) token(w http.ResponseWriter, r *http.Request, body map[string]string) {
	if r.Header.Get("username") != s.Username || r.Header.Get("password") != s.Password ||
		body["app_key"] != s.AppKey || body["app_secret"] != s.AppSecret {
		// As the sandbox answers: a raw line break inside the string.
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, "{\n  \"statusCode\": \"9999\",\n  \"statusMessage\": \"Invalid or unrecognized access credentials.\n\"\n}")
		return
	}
	if r.URL.Path == "/auth/refresh-token" {
		if !s.refresh[body["refresh_token"]] {
			writeJSON(w, http.StatusOK, map[string]string{"statusCode": "9999", "statusMessage": "System error"})
			return
		}
		delete(s.refresh, body["refresh_token"])
	}
	id, ref := s.next("tok"), s.next("ref")
	s.tokens[id], s.refresh[ref] = true, true
	writeJSON(w, http.StatusOK, map[string]any{"statusCode": "0000", "statusMessage": "Successful",
		"id_token": id, "refresh_token": ref, "expires_in": 3600, "token_type": "Bearer"})
}

func (s *Server) create(w http.ResponseWriter, b map[string]string) {
	amt, err := strconv.ParseFloat(b["amount"], 64)
	switch {
	case b["mode"] != "":
		fail(w, "2063", "invalid_mode", "Mode is not valid as per request data")
		return
	case err != nil || amt <= 0:
		fail(w, "2006", "invalid_amount", "Invalid amount")
		return
	case b["callbackURL"] == "":
		fail(w, "2049", "invalid_callback", "Invalid Merchant Callback URL")
		return
	case b["merchantInvoiceNumber"] == "" || b["payerReference"] == "":
		fail(w, "2065", "missing_field", "Mendatory field missing")
		return
	case b["currency"] != "BDT":
		fail(w, "2007", "invalid_currency", "Invalid currency.")
		return
	case b["intent"] != "sale":
		fail(w, "2008", "invalid_intent", "Invalid intent")
		return
	}
	p := &Payment{PaymentID: s.next("TR0011"), Invoice: b["merchantInvoiceNumber"], Payer: b["payerReference"],
		CallbackURL: b["callbackURL"], Amount: b["amount"], Currency: b["currency"], Intent: b["intent"], Status: Initiated}
	s.payments[p.PaymentID] = p
	back := func(st string) string { return s.back(p, st).URL }
	writeJSON(w, http.StatusOK, map[string]string{
		"paymentId": p.PaymentID, "bkashURL": s.URL + "/pay?paymentId=" + p.PaymentID,
		"callbackURL": p.CallbackURL, "successCallbackURL": back("success"), "failureCallbackURL": back("failure"),
		"cancelledCallbackURL": back("cancel"), "amount": p.Amount, "currency": p.Currency, "intent": p.Intent,
		"merchantInvoiceNumber": p.Invoice, "transactionStatus": p.Status, "signature": "fake",
		"paymentCreateTime": stamp(time.Now())})
}

func (s *Server) execute(w http.ResponseWriter, b map[string]string) {
	p := s.payments[b["paymentId"]]
	switch {
	case p == nil:
		fail(w, "2002", "invalid_payment_id", "Invalid Payment ID")
	case p.Status == Completed:
		fail(w, "2062", "payment_already_completed", "The payment has already been completed")
	case p.ExecuteTried:
		fail(w, "2117", "payment_execution_completed", "The payment execution has already been completed")
	case p.Status != Initiated || !p.Authorized:
		p.ExecuteTried = true // bKash: no reuse after an execute attempt
		fail(w, "2056", "invalid_payment_state", "Invalid Payment State")
	default:
		p.ExecuteTried = true
		p.Status, p.TrxID, p.Executed = Completed, s.next("BK"), time.Now()
		writeJSON(w, http.StatusOK, map[string]string{"paymentId": p.PaymentID, "trxId": p.TrxID,
			"transactionStatus": p.Status, "amount": p.Amount, "currency": p.Currency, "intent": p.Intent,
			"paymentExecuteTime": stamp(p.Executed), "merchantInvoiceNumber": p.Invoice, "payerType": "Customer",
			"payerReference": p.Payer, "payerAccount": "01770618575", "maxRefundableAmount": p.Amount})
	}
}

func (s *Server) query(w http.ResponseWriter, b map[string]string) {
	p := s.payments[b["paymentId"]]
	if p == nil {
		fail(w, "2002", "invalid_payment_id", "Invalid Payment ID")
		return
	}
	v := map[string]string{"paymentId": p.PaymentID, "payerReference": p.Payer, "payerType": "Customer",
		"amount": p.Amount, "currency": p.Currency, "intent": p.Intent, "merchantInvoice": p.Invoice,
		"transactionStatus": p.Status, "verificationStatus": "Incomplete", "maxRefundableAmount": p.Amount}
	if p.Authorized {
		v["verificationStatus"] = "Complete"
		v["payerAccount"] = "01770618575"
	}
	if p.Status == Completed {
		v["trxId"] = p.TrxID
		v["paymentExecuteTime"] = stamp(p.Executed)
		v["serviceFee"] = "0.00"
	}
	writeJSON(w, http.StatusOK, v)
}

func poisha(taka string) int64 {
	f, err := strconv.ParseFloat(taka, 64)
	if err != nil {
		return -1
	}
	return int64(f*100 + 0.5)
}

func (s *Server) paid(w http.ResponseWriter, b map[string]string) *Payment {
	p := s.payments[b["paymentId"]]
	switch {
	case p == nil:
		fail(w, "2002", "invalid_payment_id", "Invalid Payment ID")
	case p.Status != Completed:
		fail(w, "2127", "transaction_not_completed", "Transaction not yet completed")
	case b["trxId"] != p.TrxID:
		fail(w, "3045", "ERROR_REFUND_TRANSACTION_ID_MISMATCH", "Invalid TrxID")
	default:
		return p
	}
	return nil
}

func (s *Server) refund(w http.ResponseWriter, b map[string]string) {
	p := s.paid(w, b)
	if p == nil {
		return
	}
	switch {
	case b["sku"] == "":
		fail(w, "2073", "invalid_sku", "Invalid SKU")
		return
	case b["reason"] == "":
		fail(w, "2078", "invalid_reason", "Invalid Reason")
		return
	case len(p.Refunds) >= 10:
		fail(w, "2074", "not_reversible", "The transaction cannot be reversed")
		return
	}
	left := poisha(p.Amount)
	for _, r := range p.Refunds {
		left -= poisha(r.Amount)
	}
	amt := poisha(b["refundAmount"])
	if amt <= 0 || amt > left {
		fail(w, "2072", "refund_amount_exceed_payment_amount", "Refund amount not valid")
		return
	}
	r := Refund{RefundTrxID: s.next("RF"), Amount: fmt.Sprintf("%d.%02d", amt/100, amt%100),
		SKU: b["sku"], Reason: b["reason"], At: time.Now()}
	p.Refunds = append(p.Refunds, r)
	writeJSON(w, http.StatusOK, map[string]string{"originalTrxId": p.TrxID, "refundTrxId": r.RefundTrxID,
		"refundTransactionStatus": Completed, "originalTrxAmount": p.Amount, "refundAmount": r.Amount,
		"currency": "BDT", "completedTime": stamp(r.At), "sku": r.SKU, "reason": r.Reason})
}

func (s *Server) refundStatus(w http.ResponseWriter, b map[string]string) {
	p := s.paid(w, b)
	if p == nil {
		return
	}
	list := []map[string]string{}
	// Newest first, as one of bKash's samples has it.
	for i := len(p.Refunds) - 1; i >= 0; i-- {
		r := p.Refunds[i]
		list = append(list, map[string]string{"refundTrxId": r.RefundTrxID, "refundTransactionStatus": Completed,
			"refundAmount": r.Amount, "completedTime": local(r.At)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"originalTrxId": p.TrxID, "originalTrxAmount": p.Amount,
		"originalTrxCompletedTime": stamp(p.Executed), "refundTransactions": list})
}

func (s *Server) back(p *Payment, status string) Callback {
	q := url.Values{"paymentID": {p.PaymentID}, "status": {status}, "signature": {"fake"}}
	u := p.CallbackURL
	if strings.Contains(u, "?") {
		u += "&" + q.Encode()
	} else {
		u += "?" + q.Encode()
	}
	return Callback{URL: u, Query: q}
}

func (s *Server) get(t testing.TB, id string) *Payment {
	t.Helper()
	p := s.payments[id]
	if p == nil {
		t.Fatalf("bkashtest: no payment %q", id)
	}
	return p
}

// Authorize plays a payer who entered their wallet, OTP and PIN; the
// payment waits for the merchant's execute. Returns the success callback.
func (s *Server) Authorize(t testing.TB, paymentID string) Callback {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.get(t, paymentID)
	p.Authorized = true
	return s.back(p, "success")
}

// Fail plays a payer whose payment failed (wrong PIN, low balance). bKash
// still reports it Initiated.
func (s *Server) Fail(t testing.TB, paymentID string) Callback {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.back(s.get(t, paymentID), "failure")
}

// Cancel plays a payer who pressed cancel. bKash still reports it
// Initiated.
func (s *Server) Cancel(t testing.TB, paymentID string) Callback {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.back(s.get(t, paymentID), "cancel")
}

// SetStatus forces a payment's transactionStatus (Expired, …).
func (s *Server) SetStatus(t testing.TB, paymentID, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.get(t, paymentID).Status = status
}

// SetAmount makes bKash report another amount (a tampered payment).
func (s *Server) SetAmount(t testing.TB, paymentID, taka string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.get(t, paymentID).Amount = taka
}

// ExpireTokens drops every id_token, as bKash does after an hour; refresh
// tokens still work.
func (s *Server) ExpireTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens = map[string]bool{}
}

// Payment returns a copy of a payment.
func (s *Server) Payment(t testing.TB, paymentID string) Payment {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := *s.get(t, paymentID)
	p.Refunds = append([]Refund(nil), p.Refunds...)
	return p
}

// Count returns how often a path was called.
func (s *Server) Count(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Calls[path]
}

// LastAuth returns the Authorization header of the last payment call.
func (s *Server) LastAuth() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Auth
}
