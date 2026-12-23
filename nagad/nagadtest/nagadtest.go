// Package nagadtest is a fake Nagad checkout for tests: initialize,
// complete and verify/payment, in memory, behind an httptest.Server, with
// real RSA on both sides. The fake makes both key pairs: give the client
// Server.MerchantPrivateKey and Server.NagadPublicKey, point
// nagad.Config.BaseURL at Server.URL, then play the payer with Pay, Fail or
// Cancel and follow the returned callback as Nagad would send the payer
// back.
package nagadtest

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msrsiddik/apicorex-paygate/nagad"
)

// Payment states as Nagad reports them.
const (
	Initiated = "Initiated" // initialised, maybe completed, payer not done
	Success   = "Success"
	Aborted   = "Aborted"
	Failed    = "Failed"
)

// Payment is one payment the fake holds.
type Payment struct {
	RefID, OrderID, MerchantID string
	Amount                     string // taka, as completed
	Currency                   string
	CallbackURL                string
	Info                       map[string]string // additionalMerchantInfo
	Completed                  bool
	Status                     string
	IssuerRef                  string
	PaidAt                     time.Time
	challenge                  string
}

// Callback is where Nagad sends the payer back: GET URL.
type Callback struct {
	URL   string
	Query url.Values
}

// Server is the fake.
type Server struct {
	*httptest.Server
	MerchantID string
	// MerchantPrivateKey and NagadPublicKey are PEM, for nagad.Config.
	MerchantPrivateKey, NagadPublicKey string
	// BadSignature makes the fake sign its answers with a wrong key.
	BadSignature bool
	// RandomKey names the initialize answer's challenge "random", as the
	// integration guide's example does.
	RandomKey bool

	merchantPub *rsa.PublicKey
	nagadPriv   *rsa.PrivateKey
	otherPriv   *rsa.PrivateKey

	mu       sync.Mutex
	payments map[string]*Payment // by RefID
	seq      int
	// Calls counts requests by first path segment after the base.
	Calls map[string]int
}

var (
	keysOnce sync.Once
	keys     [3]*rsa.PrivateKey
)

// New starts a fake for the merchant; closed with the test. Key pairs are
// made once per test binary.
func New(t testing.TB, merchantID string) *Server {
	keysOnce.Do(func() {
		for i := range keys {
			k, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				panic(err)
			}
			keys[i] = k
		}
	})
	merchant, ng := keys[0], keys[1]
	pkcs8, err := x509.MarshalPKCS8PrivateKey(merchant)
	if err != nil {
		t.Fatal(err)
	}
	pkix, err := x509.MarshalPKIXPublicKey(&ng.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{MerchantID: merchantID,
		MerchantPrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})),
		NagadPublicKey:     string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pkix})),
		merchantPub:        &merchant.PublicKey, nagadPriv: ng, otherPriv: keys[2],
		payments: map[string]*Payment{}, Calls: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func refuse(w http.ResponseWriter, reason, msg string) {
	// As the sandbox answers: 422, with a devMessage.
	writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"reason": reason, "message": msg,
		"devMessage": "Error from RPG::::" + msg})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	key := strings.Join(parts[:min(2, len(parts))], "/")
	s.Calls[key]++
	if r.Method == http.MethodGet && parts[0] == "pay" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, "<!doctype html><title>Nagad</title><p>fake Nagad payment %s</p>", r.URL.Query().Get("ref"))
		return
	}
	if r.Header.Get("X-KM-Api-Version") != nagad.APIVersion || r.Header.Get("X-KM-IP-V4") == "" || r.Header.Get("X-KM-Client-Type") == "" {
		refuse(w, "HEADER_MISSING", "X-KM headers are required")
		return
	}
	switch {
	case r.Method == http.MethodPost && key == "check-out/initialize" && len(parts) == 4:
		s.initialize(w, r, parts[2], parts[3])
	case r.Method == http.MethodPost && key == "check-out/complete" && len(parts) == 3:
		s.complete(w, r, parts[2])
	case r.Method == http.MethodGet && key == "verify/payment" && len(parts) == 3:
		s.verify(w, parts[2])
	default:
		http.NotFound(w, r)
	}
}

// open reads a sealed request: decrypts with Nagad's key and checks the
// merchant's signature.
func (s *Server) open(r *http.Request, into any) (map[string]any, error) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return nil, err
	}
	data, _ := body["sensitiveData"].(string)
	sig, _ := body["signature"].(string)
	plain, err := nagad.Open(s.nagadPriv, data)
	if err != nil {
		return nil, fmt.Errorf("sensitiveData: %w", err)
	}
	if err := nagad.VerifySignature(s.merchantPub, plain, sig); err != nil {
		return nil, fmt.Errorf("signature: %w", err)
	}
	return body, json.Unmarshal(plain, into)
}

func (s *Server) sealed(v any) map[string]string {
	plain, _ := json.Marshal(v)
	data, _ := nagad.Seal(s.merchantPub, plain)
	signer := s.nagadPriv
	if s.BadSignature {
		signer = s.otherPriv
	}
	sig, _ := nagad.Sign(signer, plain)
	return map[string]string{"sensitiveData": data, "signature": sig}
}

func (s *Server) initialize(w http.ResponseWriter, r *http.Request, merchantID, orderID string) {
	var in struct{ MerchantID, Datetime, OrderID, Challenge string }
	if _, err := s.open(r, &in); err != nil {
		refuse(w, "INVALID_SENSITIVE_DATA", err.Error())
		return
	}
	if merchantID != s.MerchantID || in.MerchantID != merchantID || in.OrderID != orderID || in.Challenge == "" {
		refuse(w, "INVALID_MERCHANT", "merchant or order does not match")
		return
	}
	if _, err := time.Parse("20060102150405", in.Datetime); err != nil {
		refuse(w, "INVALID_DATETIME", "datetime")
		return
	}
	for _, p := range s.payments {
		if p.OrderID == orderID {
			refuse(w, "DUPLICATE_ORDER_ID", "order id already used")
			return
		}
	}
	s.seq++
	p := &Payment{RefID: fmt.Sprintf("MDK%010d%s", s.seq, orderID[:min(4, len(orderID))]), OrderID: orderID,
		MerchantID: merchantID, Status: Initiated, challenge: fmt.Sprintf("nc%038d", s.seq)}
	s.payments[p.RefID] = p
	key := "challenge"
	if s.RandomKey {
		key = "random"
	}
	writeJSON(w, http.StatusOK, s.sealed(map[string]string{"paymentReferenceId": p.RefID, key: p.challenge,
		"acceptDateTime": time.Now().Format("20060102150405")}))
}

func (s *Server) complete(w http.ResponseWriter, r *http.Request, ref string) {
	p := s.payments[ref]
	if p == nil {
		refuse(w, "INVALID_PAYMENT_REF", "no such payment")
		return
	}
	var in struct{ MerchantID, OrderID, CurrencyCode, Amount, Challenge string }
	body, err := s.open(r, &in)
	if err != nil {
		refuse(w, "INVALID_SENSITIVE_DATA", err.Error())
		return
	}
	amt, aerr := strconv.ParseFloat(in.Amount, 64)
	switch {
	case p.Completed:
		refuse(w, "ALREADY_COMPLETED", "checkout already completed")
	case in.MerchantID != s.MerchantID || in.OrderID != p.OrderID:
		refuse(w, "INVALID_MERCHANT", "merchant or order does not match")
	case in.Challenge != p.challenge:
		refuse(w, "INVALID_CHALLENGE", "challenge does not match")
	case in.CurrencyCode != nagad.CurrencyBDT || aerr != nil || amt <= 0:
		refuse(w, "INVALID_AMOUNT", "amount or currency")
	default:
		cb, _ := body["merchantCallbackURL"].(string)
		if cb == "" {
			refuse(w, "INVALID_CALLBACK", "merchantCallbackURL is required")
			return
		}
		p.Completed, p.Amount, p.Currency, p.CallbackURL = true, in.Amount, in.CurrencyCode, cb
		if info, ok := body["additionalMerchantInfo"].(map[string]any); ok {
			p.Info = map[string]string{}
			for k, v := range info {
				p.Info[k] = fmt.Sprint(v)
			}
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "Success",
			"callBackUrl": s.URL + "/pay?ref=" + url.QueryEscape(p.RefID)})
	}
}

func (s *Server) verify(w http.ResponseWriter, ref string) {
	p := s.payments[ref]
	if p == nil {
		refuse(w, "INVALID_PAYMENT_REF", "no such payment")
		return
	}
	v := map[string]any{"merchantId": p.MerchantID, "orderId": p.OrderID, "paymentRefId": p.RefID,
		"amount": p.Amount, "clientMobileNo": "", "merchantMobileNo": "01700000000",
		"orderDateTime": "", "issuerPaymentDateTime": "", "issuerPaymentRefNo": "",
		"additionalMerchantInfo": p.Info, "status": p.Status, "statusCode": "000"}
	if p.Status == Success {
		v["clientMobileNo"] = "017****8575"
		v["issuerPaymentRefNo"] = p.IssuerRef
		v["issuerPaymentDateTime"] = p.PaidAt.In(time.FixedZone("BDT", 6*3600)).Format("20060102150405")
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) get(t testing.TB, ref string) *Payment {
	t.Helper()
	p := s.payments[ref]
	if p == nil {
		t.Fatalf("nagadtest: no payment %q", ref)
	}
	if !p.Completed {
		t.Fatalf("nagadtest: payment %q was never completed", ref)
	}
	return p
}

func (s *Server) back(p *Payment, status, code, msg string) Callback {
	q := url.Values{"merchant": {p.MerchantID}, "order_id": {p.OrderID}, "payment_ref_id": {p.RefID},
		"status": {status}, "status_code": {code}, "message": {msg},
		"payment_dt": {time.Now().Format("20060102150405")}, "issuer_payment_ref": {p.IssuerRef}}
	u := p.CallbackURL
	if strings.Contains(u, "?") {
		u += "&" + q.Encode()
	} else {
		u += "?" + q.Encode()
	}
	return Callback{URL: u, Query: q}
}

// Pay plays a payer who paid. Returns the callback.
func (s *Server) Pay(t testing.TB, ref string) Callback {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.get(t, ref)
	s.seq++
	p.Status, p.IssuerRef, p.PaidAt = Success, fmt.Sprintf("NG%08d", s.seq), time.Now()
	return s.back(p, Success, "00_0000_000", "Successful Transaction")
}

// Fail plays a payment that failed (wrong PIN, low balance).
func (s *Server) Fail(t testing.TB, ref string) Callback {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.get(t, ref)
	p.Status = Failed
	return s.back(p, Failed, "00_1000_001", "Transaction failed")
}

// Cancel plays a payer who pressed cancel.
func (s *Server) Cancel(t testing.TB, ref string) Callback {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.get(t, ref)
	p.Status = Aborted
	return s.back(p, Aborted, "00_1000_002", "Transaction aborted")
}

// SetStatus forces the status Nagad reports (OtpSent, Fraud, …).
func (s *Server) SetStatus(t testing.TB, ref, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.get(t, ref).Status = status
}

// SetAmount makes Nagad report another amount (a tampered payment).
func (s *Server) SetAmount(t testing.TB, ref, taka string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.get(t, ref).Amount = taka
}

// Payment returns a copy of a payment.
func (s *Server) Payment(t testing.TB, ref string) Payment {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *s.get(t, ref)
}

// Count returns how often an endpoint was called: "check-out/initialize",
// "check-out/complete" or "verify/payment".
func (s *Server) Count(endpoint string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Calls[endpoint]
}
