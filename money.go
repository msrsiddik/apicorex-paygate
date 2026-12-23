package paygate

import (
	"crypto/rand"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Taka renders poisha as the decimal taka string gateways take: 125050 is
// "1250.50". Integer arithmetic only: the amount sent must equal the amount
// owed to the poisha, and a float round-trip is how that stops being true.
func Taka(poisha int64) string {
	neg := poisha < 0
	if neg {
		poisha = -poisha
	}
	s := strconv.FormatInt(poisha/100, 10) + "." + fmt.Sprintf("%02d", poisha%100)
	if neg {
		return "-" + s
	}
	return s
}

// ParseTaka reads a gateway's decimal taka amount as poisha: "1250.5" and
// "1250.50" are both 125050. A third decimal digit is an error, not rounded:
// it is not money any gateway here moves.
func ParseTaka(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("paygate: empty amount")
	}
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" {
		whole = "0"
	}
	for _, r := range whole + frac {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("paygate: bad amount %q", s)
		}
	}
	switch {
	case len(frac) == 0:
		frac = "00"
	case len(frac) == 1:
		frac += "0"
	case len(frac) > 2:
		if strings.TrimRight(frac[2:], "0") != "" {
			return 0, fmt.Errorf("paygate: bad amount %q: more than two decimals", s)
		}
		frac = frac[:2]
	}
	taka, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || taka > (1<<62)/100 {
		return 0, fmt.Errorf("paygate: bad amount %q", s)
	}
	p, _ := strconv.ParseInt(frac, 10, 64)
	total := taka*100 + p
	if neg {
		total = -total
	}
	return total, nil
}

// tranIDAlphabet is Crockford's base32: no I, L, O or U to misread.
const tranIDAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// TranIDLength is NewTranID's length: Nagad's order ID allows 20.
const TranIDLength = 20

// NewTranID returns a random 20-character ID of capital letters and digits
// (100 bits), acceptable as a tran_id to every gateway here. prefix, if any,
// takes the first characters (letters and digits only; at most 6).
func NewTranID(prefix string) string {
	if len(prefix) > 6 {
		prefix = prefix[:6]
	}
	prefix = strings.ToUpper(prefix)
	b := make([]byte, TranIDLength-len(prefix))
	if _, err := rand.Read(b); err != nil {
		panic("paygate: no randomness: " + err.Error())
	}
	for i := range b {
		b[i] = tranIDAlphabet[int(b[i])%len(tranIDAlphabet)]
	}
	return prefix + string(b)
}

// CallbackValues is a callback request's query and form values together, as
// Provider.CallbackRef and Verify take them. Form values win on a clash. The
// body is read at most 64 KiB.
func CallbackValues(r *http.Request) url.Values {
	out := url.Values{}
	for k, v := range r.URL.Query() {
		out[k] = append([]string(nil), v...)
	}
	if r.Body != nil && r.Method != http.MethodGet {
		r.Body = http.MaxBytesReader(nil, r.Body, 64<<10)
		if err := r.ParseForm(); err == nil {
			for k, v := range r.PostForm {
				out[k] = append([]string(nil), v...)
			}
		}
	}
	return out
}
