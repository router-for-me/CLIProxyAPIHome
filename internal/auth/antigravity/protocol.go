package antigravity

import (
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// ParseExactJSONInt64 parses an exact int64 value from a JSON number or a string
// strictly matching RFC 8259 JSON number grammar (including exact decimal and scientific
// notation such as 1.5e2/"1.5e2" and 100.0/"100.0", with no surrounding whitespace,
// leading plus sign, or leading zeros). Fractional values and values outside
// [math.MinInt64, math.MaxInt64] return (0, false).
func ParseExactJSONInt64(res ojson.Result) (int64, bool) {
	if !res.Exists() || res.Type == ojson.Null {
		return 0, false
	}
	var raw string
	switch res.Type {
	case ojson.Number:
		raw = strings.TrimSpace(res.Raw)
	case ojson.String:
		raw = res.Str
	default:
		return 0, false
	}
	if !isStrictJSONNumber(raw) {
		return 0, false
	}
	if n, errParse := strconv.ParseInt(raw, 10, 64); errParse == nil {
		return n, true
	}
	return parseExactDecimalInt64(raw)
}

// isStrictJSONNumber validates s against RFC 8259 JSON number grammar:
// -?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?
func isStrictJSONNumber(s string) bool {
	n := len(s)
	if n == 0 {
		return false
	}
	i := 0
	if s[i] == '-' {
		i++
		if i == n {
			return false
		}
	}
	if s[i] == '0' {
		i++
	} else if s[i] >= '1' && s[i] <= '9' {
		i++
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < n && s[i] == '.' {
		i++
		if i == n || s[i] < '0' || s[i] > '9' {
			return false
		}
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}
	if i < n && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < n && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if i == n || s[i] < '0' || s[i] > '9' {
			return false
		}
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}
	return i == n
}

func parseExactDecimalInt64(raw string) (int64, bool) {
	if !strings.ContainsAny(raw, ".eE") {
		return 0, false
	}
	s := raw
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	} else if strings.HasPrefix(s, "+") {
		return 0, false
	}
	if s == "" {
		return 0, false
	}

	mantissa := s
	var exp int64
	if idx := strings.IndexAny(s, "eE"); idx >= 0 {
		mantissa = s[:idx]
		expPart := s[idx+1:]
		if expPart == "" {
			return 0, false
		}
		parsedExp, errExp := strconv.ParseInt(expPart, 10, 64)
		if errExp != nil {
			return 0, false
		}
		exp = parsedExp
	}

	intPart := mantissa
	fracPart := ""
	if dot := strings.IndexByte(mantissa, '.'); dot >= 0 {
		if strings.IndexByte(mantissa[dot+1:], '.') >= 0 {
			return 0, false
		}
		intPart = mantissa[:dot]
		fracPart = mantissa[dot+1:]
		if intPart == "" || fracPart == "" {
			return 0, false
		}
	}
	if intPart == "" {
		return 0, false
	}
	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return 0, false
		}
	}
	for i := 0; i < len(fracPart); i++ {
		if fracPart[i] < '0' || fracPart[i] > '9' {
			return 0, false
		}
	}

	digits := strings.TrimLeft(intPart+fracPart, "0")
	if digits == "" {
		return 0, true
	}

	fracLen := int64(len(fracPart))
	if exp < math.MinInt64+fracLen {
		return 0, false
	}
	shift := exp - fracLen
	if shift < 0 {
		if shift < -int64(len(digits)) {
			return 0, false
		}
		cut := len(digits) + int(shift)
		for i := cut; i < len(digits); i++ {
			if digits[i] != '0' {
				return 0, false
			}
		}
		digits = digits[:cut]
		if digits == "" {
			return 0, true
		}
	} else if shift > 0 {
		if shift > 19 || int64(len(digits))+shift > 19 {
			return 0, false
		}
		digits += strings.Repeat("0", int(shift))
	}

	if neg {
		digits = "-" + digits
	}
	n, errParse := strconv.ParseInt(digits, 10, 64)
	if errParse != nil {
		return 0, false
	}
	return n, true
}

// GoogleRPCStatusCode preserves explicit HTTP errors and maps canonical
// Google RPC codes or names. A numeric code takes precedence over a name.
func GoogleRPCStatusCode(rpcCode int, rpcStatus string, isScopeInsufficient bool) int {
	if rpcCode >= http.StatusBadRequest && rpcCode <= 599 {
		return rpcCode
	}

	// Index by the numeric value of google.rpc.Code.
	statuses := [...]struct {
		name string
		code int
	}{
		1:  {"CANCELLED", 499},
		2:  {"UNKNOWN", http.StatusInternalServerError},
		3:  {"INVALID_ARGUMENT", http.StatusBadRequest},
		4:  {"DEADLINE_EXCEEDED", http.StatusGatewayTimeout},
		5:  {"NOT_FOUND", http.StatusNotFound},
		6:  {"ALREADY_EXISTS", http.StatusConflict},
		7:  {"PERMISSION_DENIED", http.StatusForbidden},
		8:  {"RESOURCE_EXHAUSTED", http.StatusTooManyRequests},
		9:  {"FAILED_PRECONDITION", http.StatusBadRequest},
		10: {"ABORTED", http.StatusConflict},
		11: {"OUT_OF_RANGE", http.StatusBadRequest},
		12: {"UNIMPLEMENTED", http.StatusNotImplemented},
		13: {"INTERNAL", http.StatusInternalServerError},
		14: {"UNAVAILABLE", http.StatusServiceUnavailable},
		15: {"DATA_LOSS", http.StatusInternalServerError},
		16: {"UNAUTHENTICATED", http.StatusUnauthorized},
	}
	if rpcCode > 0 && rpcCode < len(statuses) {
		return statuses[rpcCode].code
	}
	name := strings.ToUpper(strings.TrimSpace(rpcStatus))
	for _, status := range statuses[1:] {
		if name == status.name {
			return status.code
		}
	}
	if isScopeInsufficient {
		return http.StatusForbidden
	}
	return http.StatusBadGateway
}
