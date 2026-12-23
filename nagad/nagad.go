// Package nagad is a paygate.Provider for Nagad's online payment gateway
// (API v-0.2.0, "check-out").
//
// Flow: Start initialises a checkout (a challenge exchanged under RSA:
// encrypted to Nagad's public key, signed with the merchant's private key),
// then completes it with the amount; the payer goes to the callBackUrl
// Nagad returns. Nagad sends the payer back to ReturnURL with order_id,
// payment_ref_id and status in the query. The query is not signed, so
// Verify and Query always ask Nagad (verify/payment) what happened.
//
// Nagad names the payment by its payment reference: keep
// Started.GatewayRef with the intent, Query needs it. Nagad gives merchants
// no refund API: Refund is paygate.ErrNotSupported (refunds go through
// Nagad's merchant panel).
//
// TranID is Nagad's orderId: 5 to 20 letters and digits
// (paygate.NewTranID fits).
package nagad

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/msrsiddik/apicorex-paygate"
	"github.com/msrsiddik/apicorex-paygate/internal/wire"
)

// Base URLs. The sandbox host answered on 2026-12-23 (the older
// http://sandbox.mynagad.com:10080 one no longer resolves); the live one is
// from the field, as Nagad publishes no public API pages.
const (
	LiveURL    = "https://api.mynagad.com/api/dfs"
	SandboxURL = "https://sandbox-ssl.mynagad.com/api/dfs"
)

// APIVersion goes in X-KM-Api-Version.
const APIVersion = "v-0.2.0"

// CurrencyBDT is Nagad's code for taka.
const CurrencyBDT = "050"

// Config is one Nagad merchant.
type Config struct {
	MerchantID string
	// MerchantPrivateKey is the merchant's RSA private key, PEM or the bare
	// base64 Nagad's onboarding hands out (PKCS#8 or PKCS#1).
	MerchantPrivateKey string
	// NagadPublicKey is Nagad's RSA public key, PEM or bare base64.
	NagadPublicKey string
	// Sandbox selects the sandbox. Ignored when BaseURL is set.
	Sandbox bool
	// BaseURL overrides the base (through …/api/dfs): a test server
	// (nagadtest), or a host Nagad gave.
	BaseURL string
	// ClientIP goes in X-KM-IP-V4. Defaults to 127.0.0.1; Nagad checks the
	// calling server's address against its allow-list, not this header.
	ClientIP string
	// HTTPClient defaults to a 30-second client.
	HTTPClient wire.Doer
	// Now is the clock for request times; nil is time.Now.
	Now func() time.Time
}

// Client is a Nagad merchant. Safe for concurrent use.
type Client struct {
	cfg   Config
	base  string
	http  wire.Doer
	priv  *rsa.PrivateKey
	nagad *rsa.PublicKey
}

// New returns a client for the merchant.
func New(cfg Config) (*Client, error) {
	if cfg.MerchantID == "" || cfg.MerchantPrivateKey == "" || cfg.NagadPublicKey == "" {
		return nil, fmt.Errorf("%w: nagad: MerchantID, MerchantPrivateKey and NagadPublicKey are required", paygate.ErrInvalid)
	}
	priv, err := ParsePrivateKey(cfg.MerchantPrivateKey)
	if err != nil {
		return nil, err
	}
	pub, err := ParsePublicKey(cfg.NagadPublicKey)
	if err != nil {
		return nil, err
	}
	c := &Client{cfg: cfg, http: cfg.HTTPClient, priv: priv, nagad: pub}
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
	if c.cfg.ClientIP == "" {
		c.cfg.ClientIP = "127.0.0.1"
	}
	return c, nil
}

var _ paygate.Provider = (*Client)(nil)

// Name is "nagad".
func (c *Client) Name() string { return "nagad" }

func (c *Client) now() time.Time {
	if c.cfg.Now != nil {
		return c.cfg.Now()
	}
	return time.Now()
}

var dhaka = time.FixedZone("Asia/Dhaka", 6*3600)

func keyDER(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if b, _ := pem.Decode([]byte(s)); b != nil {
		return b.Bytes, nil
	}
	der, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(s), ""))
	if err != nil {
		return nil, fmt.Errorf("%w: nagad: key is neither PEM nor base64", paygate.ErrInvalid)
	}
	return der, nil
}

// ParsePrivateKey reads an RSA private key: PEM or bare base64, PKCS#8 or
// PKCS#1.
func ParsePrivateKey(s string) (*rsa.PrivateKey, error) {
	der, err := keyDER(s)
	if err != nil {
		return nil, err
	}
	if k, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		if rk, ok := k.(*rsa.PrivateKey); ok {
			return rk, nil
		}
		return nil, fmt.Errorf("%w: nagad: private key is not RSA", paygate.ErrInvalid)
	}
	if k, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return k, nil
	}
	return nil, fmt.Errorf("%w: nagad: unreadable private key", paygate.ErrInvalid)
}

// ParsePublicKey reads an RSA public key: PEM or bare base64, PKIX or
// PKCS#1.
func ParsePublicKey(s string) (*rsa.PublicKey, error) {
	der, err := keyDER(s)
	if err != nil {
		return nil, err
	}
	if k, err := x509.ParsePKIXPublicKey(der); err == nil {
		if rk, ok := k.(*rsa.PublicKey); ok {
			return rk, nil
		}
		return nil, fmt.Errorf("%w: nagad: public key is not RSA", paygate.ErrInvalid)
	}
	if k, err := x509.ParsePKCS1PublicKey(der); err == nil {
		return k, nil
	}
	return nil, fmt.Errorf("%w: nagad: unreadable public key", paygate.ErrInvalid)
}

// Seal encrypts plain to pub (PKCS#1 v1.5) as base64: Nagad's sensitiveData.
func Seal(pub *rsa.PublicKey, plain []byte) (string, error) {
	b, err := rsa.EncryptPKCS1v15(rand.Reader, pub, plain)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// Open decrypts Nagad's sensitiveData with priv.
func Open(priv *rsa.PrivateKey, sealed string) ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return nil, err
	}
	return rsa.DecryptPKCS1v15(nil, priv, b)
}

// Sign is SHA256withRSA over plain, base64.
func Sign(priv *rsa.PrivateKey, plain []byte) (string, error) {
	sum := sha256.Sum256(plain)
	b, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// VerifySignature checks a base64 SHA256withRSA signature.
func VerifySignature(pub *rsa.PublicKey, plain []byte, sig string) error {
	b, err := base64.StdEncoding.DecodeString(sig)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(plain)
	return rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], b)
}

func (c *Client) header() http.Header {
	h := http.Header{}
	h.Set("X-KM-Api-Version", APIVersion)
	h.Set("X-KM-IP-V4", c.cfg.ClientIP)
	h.Set("X-KM-Client-Type", "PC_WEB")
	return h
}

// reply is the error fields Nagad answers with.
type reply struct {
	Reason     string `json:"reason"`
	Message    string `json:"message"`
	DevMessage string `json:"devMessage"`
}

func (c *Client) gatewayErr(r reply, resp wire.Response) error {
	msg := r.Message
	if r.DevMessage != "" {
		msg = strings.TrimSpace(msg + " (" + r.DevMessage + ")")
	}
	ge := &paygate.GatewayError{Gateway: c.Name(), Code: r.Reason, Message: msg}
	if !resp.OK() {
		ge.HTTPStatus = resp.Status
	}
	if ge.Code == "" && ge.Message == "" {
		ge.Message = wire.Snippet(resp.Body)
	}
	return ge
}

// sealed is a request or reply carrying sensitiveData and its signature.
type sealed struct {
	reply
	SensitiveData string `json:"sensitiveData"`
	Signature     string `json:"signature"`
}

func (c *Client) seal(v any) (data, sig string, err error) {
	plain, err := json.Marshal(v)
	if err != nil {
		return "", "", err
	}
	if data, err = Seal(c.nagad, plain); err != nil {
		return "", "", fmt.Errorf("nagad: encrypt: %w", err)
	}
	if sig, err = Sign(c.priv, plain); err != nil {
		return "", "", fmt.Errorf("nagad: sign: %w", err)
	}
	return data, sig, nil
}

var orderIDRe = regexp.MustCompile(`^[A-Za-z0-9]{5,20}$`)

func challenge() string {
	b := make([]byte, 20)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Start initialises and completes a checkout. Started.GatewayRef is the
// payment reference.
func (c *Client) Start(ctx context.Context, co paygate.Checkout) (paygate.Started, error) {
	if err := co.Validate(); err != nil {
		return paygate.Started{}, err
	}
	if !orderIDRe.MatchString(co.TranID) {
		return paygate.Started{}, fmt.Errorf("%w: nagad: TranID must be 5–20 letters and digits", paygate.ErrInvalid)
	}
	ref, ch, err := c.initialize(ctx, co.TranID)
	if err != nil {
		return paygate.Started{}, err
	}
	data, sig, err := c.seal(map[string]string{"merchantId": c.cfg.MerchantID, "orderId": co.TranID,
		"currencyCode": CurrencyBDT, "amount": paygate.Taka(co.Amount), "challenge": ch})
	if err != nil {
		return paygate.Started{}, err
	}
	body := map[string]any{"sensitiveData": data, "signature": sig, "merchantCallbackURL": co.ReturnURL}
	if len(co.Metadata) > 0 {
		body["additionalMerchantInfo"] = co.Metadata
	}
	resp, err := wire.JSON(ctx, c.http, http.MethodPost, c.base+"/check-out/complete/"+url.PathEscape(ref), c.header(), body)
	if err != nil {
		return paygate.Started{}, err
	}
	var out struct {
		reply
		Status      string `json:"status"`
		CallBackURL string `json:"callBackUrl"`
	}
	// The guide documents only callBackUrl; answers seen in the field also
	// carry status "Success". A missing status is accepted, another one not.
	if err := json.Unmarshal(resp.Body, &out); err != nil || out.CallBackURL == "" ||
		(out.Status != "" && !strings.EqualFold(out.Status, "Success")) {
		return paygate.Started{}, c.gatewayErr(out.reply, resp)
	}
	return paygate.Started{RedirectURL: out.CallBackURL, GatewayRef: ref, Raw: resp.Body}, nil
}

// initialize returns the payment reference and the challenge to complete
// with. Nagad's answer must carry Nagad's signature.
func (c *Client) initialize(ctx context.Context, orderID string) (ref, ch string, err error) {
	at := c.now().In(dhaka).Format("20060102150405")
	data, sig, err := c.seal(map[string]string{"merchantId": c.cfg.MerchantID, "datetime": at,
		"orderId": orderID, "challenge": challenge()})
	if err != nil {
		return "", "", err
	}
	endpoint := c.base + "/check-out/initialize/" + url.PathEscape(c.cfg.MerchantID) + "/" + url.PathEscape(orderID)
	resp, err := wire.JSON(ctx, c.http, http.MethodPost, endpoint, c.header(),
		map[string]string{"dateTime": at, "sensitiveData": data, "signature": sig})
	if err != nil {
		return "", "", err
	}
	var out sealed
	if err := json.Unmarshal(resp.Body, &out); err != nil || out.SensitiveData == "" {
		return "", "", c.gatewayErr(out.reply, resp)
	}
	plain, err := Open(c.priv, out.SensitiveData)
	if err != nil {
		return "", "", &paygate.GatewayError{Gateway: c.Name(), Message: "initialize answer does not decrypt with the merchant key"}
	}
	if err := VerifySignature(c.nagad, plain, out.Signature); err != nil {
		return "", "", &paygate.GatewayError{Gateway: c.Name(), Message: "initialize answer is not signed by Nagad"}
	}
	var got struct {
		PaymentReferenceID string `json:"paymentReferenceId"`
		Challenge          string `json:"challenge"`
		Random             string `json:"random"` // the guide's example names it so
	}
	err = json.Unmarshal(plain, &got)
	if got.Challenge == "" {
		got.Challenge = got.Random
	}
	if err != nil || got.PaymentReferenceID == "" || got.Challenge == "" {
		return "", "", &paygate.GatewayError{Gateway: c.Name(), Message: "initialize answer lacks the payment reference"}
	}
	return got.PaymentReferenceID, got.Challenge, nil
}

// CallbackRef reads order_id and payment_ref_id.
func (c *Client) CallbackRef(v url.Values) paygate.Ref {
	return paygate.Ref{TranID: v.Get("order_id"), GatewayRef: v.Get("payment_ref_id")}
}

// Verify asks Nagad about the payment the callback names. The callback's
// own status is never trusted.
func (c *Client) Verify(ctx context.Context, ref paygate.Ref, cb url.Values) (paygate.Result, error) {
	if ref.GatewayRef == "" {
		ref.GatewayRef = cb.Get("payment_ref_id")
	}
	return c.Query(ctx, ref)
}

// Query asks Nagad (verify/payment) about a payment by its reference.
func (c *Client) Query(ctx context.Context, ref paygate.Ref) (paygate.Result, error) {
	if ref.GatewayRef == "" {
		return paygate.Result{}, fmt.Errorf("%w: nagad: Query needs the payment reference (GatewayRef)", paygate.ErrInvalid)
	}
	resp, err := wire.Do(ctx, c.http, http.MethodGet, c.base+"/verify/payment/"+url.PathEscape(ref.GatewayRef), c.header(), nil)
	if err != nil {
		return paygate.Result{}, err
	}
	var out struct {
		reply
		MerchantID         string `json:"merchantId"`
		OrderID            string `json:"orderId"`
		PaymentRefID       string `json:"paymentRefId"`
		Amount             string `json:"amount"`
		Status             string `json:"status"`
		IssuerPaymentRefNo string `json:"issuerPaymentRefNo"`
		IssuerPaymentTime  string `json:"issuerPaymentDateTime"`
		ClientMobileNo     string `json:"clientMobileNo"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return paygate.Result{}, c.gatewayErr(reply{}, resp)
	}
	if out.Status == "" {
		// Nagad has no such payment, or refused to say.
		return paygate.Result{Status: paygate.StatusUnknown, GatewayRef: ref.GatewayRef,
			Message: strings.TrimSpace(out.Reason + " " + out.Message), Raw: resp.Body}, nil
	}
	if out.MerchantID != "" && out.MerchantID != c.cfg.MerchantID {
		return paygate.Result{}, fmt.Errorf("%w: nagad: payment belongs to merchant %s", paygate.ErrMismatch, out.MerchantID)
	}
	r := paygate.Result{TranID: out.OrderID, Currency: "BDT", GatewayRef: out.PaymentRefID, Method: "nagad",
		Message: out.Status, Raw: resp.Body}
	switch strings.ToLower(out.Status) {
	case "success":
		r.Status, r.GatewayTxn = paygate.StatusPaid, out.IssuerPaymentRefNo
		if t, err := time.ParseInLocation("20060102150405", out.IssuerPaymentTime, dhaka); err == nil {
			r.PaidAt = t.UTC()
		}
	// The integration guide's (v3.3) statuses, plus spellings seen elsewhere.
	case "orderinitiated", "initiated", "ready", "inprogress", "in_progress", "otpsent", "otpverified", "pingiven", "pending":
		r.Status = paygate.StatusPending
	case "aborted", "cancelled", "canceled", "partialcancelled", "expired":
		r.Status = paygate.StatusCanceled
	case "failed", "unknownfailed", "invalidrequest", "fraud", "rejected":
		r.Status = paygate.StatusFailed
	default:
		r.Status = paygate.StatusUnknown
	}
	if out.Amount != "" {
		amt, err := paygate.ParseTaka(out.Amount)
		if err != nil {
			return paygate.Result{}, fmt.Errorf("nagad: %w", err)
		}
		r.Amount = amt
	}
	return r, nil
}

// Refund is not offered to merchants by Nagad's API.
func (c *Client) Refund(context.Context, paygate.RefundRequest) (paygate.RefundResult, error) {
	return paygate.RefundResult{}, fmt.Errorf("nagad: refund: %w", paygate.ErrNotSupported)
}
