package paygate_test

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/msrsiddik/apicorex-paygate"
)

func TestTaka(t *testing.T) {
	for p, want := range map[int64]string{0: "0.00", 5: "0.05", 125050: "1250.50", 100: "1.00", -2550: "-25.50"} {
		if got := paygate.Taka(p); got != want {
			t.Errorf("Taka(%d) = %q, want %q", p, got, want)
		}
	}
}

func TestParseTaka(t *testing.T) {
	for s, want := range map[string]int64{"1250.50": 125050, "1250.5": 125050, "1250": 125000, " 0.05 ": 5,
		".5": 50, "-25.50": -2550, "100.000": 10000} {
		got, err := paygate.ParseTaka(s)
		if err != nil || got != want {
			t.Errorf("ParseTaka(%q) = %d, %v; want %d", s, got, err, want)
		}
	}
	for _, s := range []string{"", "abc", "1,250.00", "1250.505", "1e3", "12.3.4", "99999999999999999999"} {
		if _, err := paygate.ParseTaka(s); err == nil {
			t.Errorf("ParseTaka(%q): no error", s)
		}
	}
	// Round trip.
	for _, p := range []int64{1, 99, 100, 123456789} {
		if got, _ := paygate.ParseTaka(paygate.Taka(p)); got != p {
			t.Errorf("round trip %d = %d", p, got)
		}
	}
}

func TestNewTranID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id := paygate.NewTranID("")
		if len(id) != paygate.TranIDLength || strings.Trim(id, "0123456789ABCDEFGHJKMNPQRSTVWXYZ") != "" || seen[id] {
			t.Fatalf("bad or repeated id %q", id)
		}
		seen[id] = true
	}
	if id := paygate.NewTranID("ek"); !strings.HasPrefix(id, "EK") || len(id) != paygate.TranIDLength {
		t.Fatalf("prefixed %q", id)
	}
	if id := paygate.NewTranID("toolongprefix"); !strings.HasPrefix(id, "TOOLON") || len(id) != paygate.TranIDLength {
		t.Fatalf("long prefix %q", id)
	}
}

func TestResultCheck(t *testing.T) {
	ok := paygate.Result{Status: paygate.StatusPaid, TranID: "T1", Amount: 5000, Currency: "BDT"}
	if err := ok.Check("T1", 5000); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		r    paygate.Result
		want error
	}{
		"pending":  {paygate.Result{Status: paygate.StatusPending, TranID: "T1", Amount: 5000}, paygate.ErrNotPaid},
		"other":    {paygate.Result{Status: paygate.StatusPaid, TranID: "T2", Amount: 5000}, paygate.ErrMismatch},
		"less":     {paygate.Result{Status: paygate.StatusPaid, TranID: "T1", Amount: 4999}, paygate.ErrMismatch},
		"more":     {paygate.Result{Status: paygate.StatusPaid, TranID: "T1", Amount: 5001}, paygate.ErrMismatch},
		"currency": {paygate.Result{Status: paygate.StatusPaid, TranID: "T1", Amount: 5000, Currency: "USD"}, paygate.ErrMismatch},
	} {
		if err := c.r.Check("T1", 5000); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

func TestCheckoutValidate(t *testing.T) {
	good := paygate.Checkout{TranID: "T1", Amount: 100, ReturnURL: "https://x.test/r"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []paygate.Checkout{
		{Amount: 100, ReturnURL: "https://x.test/r"},
		{TranID: "T1", ReturnURL: "https://x.test/r"},
		{TranID: "T1", Amount: -1, ReturnURL: "https://x.test/r"},
		{TranID: "T1", Amount: 100},
		{TranID: "T1", Amount: 100, ReturnURL: "https://x.test/r", Currency: "USD"},
	} {
		if err := c.Validate(); !errors.Is(err, paygate.ErrInvalid) {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

func TestCallbackValues(t *testing.T) {
	r := httptest.NewRequest("POST", "/cb?status=success&tran_id=Q", strings.NewReader("tran_id=F&val_id=V"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	v := paygate.CallbackValues(r)
	if v.Get("status") != "success" || v.Get("tran_id") != "F" || v.Get("val_id") != "V" {
		t.Fatalf("values %v", v)
	}
	g := httptest.NewRequest("GET", "/cb?paymentID=P&status=cancel", nil)
	if v := paygate.CallbackValues(g); v.Get("paymentID") != "P" {
		t.Fatalf("get values %v", v)
	}
}

func TestStatusFinal(t *testing.T) {
	for s, want := range map[paygate.Status]bool{paygate.StatusPaid: true, paygate.StatusFailed: true, paygate.StatusCanceled: true,
		paygate.StatusPending: false, paygate.StatusUnknown: false} {
		if s.Final() != want {
			t.Errorf("%s final = %v", s, !want)
		}
	}
}
