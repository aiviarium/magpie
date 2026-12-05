package gen

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/aiviarium/sparrow/go/cbor"
)

// Diag writes CBOR in diagnostic notation (RFC 8949 section 8), the form
// Sparrow's own vectors use. Sparrow's cbor package has no writer for it.
func Diag(b []byte) (string, error) {
	v, err := cbor.Decode(b, cbor.Options{})
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	diag(&sb, v)
	return sb.String(), nil
}

func diag(sb *strings.Builder, v any) {
	switch x := v.(type) {
	case nil:
		sb.WriteString("null")
	case bool:
		sb.WriteString(strconv.FormatBool(x))
	case uint64:
		sb.WriteString(strconv.FormatUint(x, 10))
	case int64:
		sb.WriteString(strconv.FormatInt(x, 10))
	case cbor.BigNeg:
		fmt.Fprintf(sb, "-%d-1", x.N)
	case float64:
		switch {
		case math.IsNaN(x):
			sb.WriteString("NaN")
		case math.IsInf(x, 1):
			sb.WriteString("Infinity")
		case math.IsInf(x, -1):
			sb.WriteString("-Infinity")
		default:
			s := strconv.FormatFloat(x, 'g', -1, 64)
			if !strings.ContainsAny(s, ".eE") {
				s += ".0"
			}
			sb.WriteString(s)
		}
	case []byte:
		sb.WriteString("h'" + hex.EncodeToString(x) + "'")
	case string:
		q, _ := json.Marshal(x)
		sb.Write(q)
	case []any:
		sb.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				sb.WriteString(", ")
			}
			diag(sb, e)
		}
		sb.WriteByte(']')
	case cbor.Map:
		sb.WriteByte('{')
		for i, p := range x {
			if i > 0 {
				sb.WriteString(", ")
			}
			diag(sb, p.Key)
			sb.WriteString(": ")
			diag(sb, p.Value)
		}
		sb.WriteByte('}')
	case cbor.Tag:
		fmt.Fprintf(sb, "%d(", x.Number)
		diag(sb, x.Content)
		sb.WriteByte(')')
	default:
		fmt.Fprintf(sb, "<%T>", v)
	}
}
