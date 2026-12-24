package mcp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

// The implementation contract is the reviewed UTF-8 body, not the document title.
const sharedResultDesignSHA256 = "8bdace7afaaa03ca4763e0903ebf2dd5b67cda07a685d1415540f59d8fa951e9"
const sharedResultMaxBytes = 1 << 20
const sharedResultMaxFiles = 8

// All failures at this boundary deliberately omit field names, values, URLs and
// decoder errors: even an unknown JSON key can contain private source material.
var errSharedWire = errors.New("shared_result invalid wire")

type sharedResultBinding struct {
	Version        int64  `json:"version"`
	SourceTaskID   string `json:"source_task_id"`
	ExportID       string `json:"export_id"`
	ResultName     string `json:"result_name"`
	ResultRevision int64  `json:"result_revision"`
	HeadSHA        string `json:"head_sha"`
	PreviewRef     string `json:"preview_ref"`
	ScopeSHA256    string `json:"scope_sha256"`
	PublisherID    string `json:"publisher_id"`
	ReceiverID     string `json:"receiver_id"`
	EnvelopeSHA256 string `json:"envelope_sha256"`
}

func (b sharedResultBinding) valid() bool {
	return b.Version == 1 && b.ResultRevision > 0 && namedResultUUID(b.SourceTaskID) &&
		namedResultUUID(b.ExportID) && namedResultUUID(b.PublisherID) && namedResultUUID(b.ReceiverID) &&
		strings.TrimSpace(b.ResultName) != "" && utf8.RuneCountInString(b.ResultName) <= 500 &&
		namedResultSHA.MatchString(b.HeadSHA) && namedResultPreview(b.PreviewRef) &&
		utf8.RuneCountInString(b.PreviewRef) <= 2048 && sharedDigest(b.ScopeSHA256) && sharedDigest(b.EnvelopeSHA256)
}

func sharedDigest(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// strictSharedJSON checks the original bytes before decoding into a closed
// schema. No duplicate keys, invalid Unicode, floats, oversized/deep objects,
// unknown fields, trailing documents or int64 precision loss are tolerated.
func strictSharedJSON(raw []byte, target any) error {
	v, err := sharedJSONValue(raw)
	if err != nil {
		return errSharedWire
	}
	if _, binding := target.(*sharedResultBinding); binding && !sharedBindingRule.check(v) {
		return errSharedWire
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(target); err != nil {
		return errSharedWire
	}
	return nil
}

func sharedJSONValue(raw []byte) (any, error) {
	if len(raw) > 2*sharedResultMaxBytes || !utf8.Valid(raw) || !sharedUnicode(raw) {
		return nil, errSharedWire
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := sharedJSONToken(dec, 0)
	if err != nil {
		return nil, errSharedWire
	}
	if _, err = dec.Token(); err != io.EOF {
		return nil, errSharedWire
	}
	return v, nil
}

func sharedJSONToken(dec *json.Decoder, depth int) (any, error) {
	if depth > 64 {
		return nil, errSharedWire
	}
	token, err := dec.Token()
	if err != nil {
		return nil, errSharedWire
	}
	switch t := token.(type) {
	case json.Number:
		if _, err := t.Int64(); err != nil {
			return nil, errSharedWire
		}
		return t, nil
	case json.Delim:
		switch t {
		case '{':
			obj := map[string]any{}
			for dec.More() {
				key, err := dec.Token()
				if err != nil {
					return nil, errSharedWire
				}
				name, ok := key.(string)
				if !ok || !sharedASCII(name) {
					return nil, errSharedWire
				}
				if _, duplicate := obj[name]; duplicate {
					return nil, errSharedWire
				}
				obj[name], err = sharedJSONToken(dec, depth+1)
				if err != nil {
					return nil, errSharedWire
				}
			}
			if end, err := dec.Token(); err != nil || end != json.Delim('}') {
				return nil, errSharedWire
			}
			return obj, nil
		case '[':
			arr := []any{}
			for dec.More() {
				v, err := sharedJSONToken(dec, depth+1)
				if err != nil {
					return nil, errSharedWire
				}
				arr = append(arr, v)
			}
			if end, err := dec.Token(); err != nil || end != json.Delim(']') {
				return nil, errSharedWire
			}
			return arr, nil
		}
		return nil, errSharedWire
	default:
		return token, nil
	}
}

func sharedASCII(s string) bool {
	for _, r := range s {
		if r > 127 {
			return false
		}
	}
	return true
}

// encoding/json replaces lone escaped surrogates with U+FFFD. Refuse them
// before that lossy conversion; valid pairs are retained without normalization.
func sharedUnicode(raw []byte) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if i >= len(raw) || raw[i] != 'u' {
			continue
		}
		if i+4 >= len(raw) {
			return false
		}
		r, err := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		if err != nil {
			return false
		}
		i += 4
		if r >= 0xdc00 && r <= 0xdfff {
			return false
		}
		if r >= 0xd800 && r <= 0xdbff {
			if i+6 >= len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
				return false
			}
			low, err := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
			if err != nil || low < 0xdc00 || low > 0xdfff {
				return false
			}
			i += 6
		}
	}
	return true
}

// canonicalSharedJSON implements design v2's sort_keys/separators/ensure_ascii
// contract. Go's standard encoder always escapes U+2028/U+2029, so it cannot
// produce these exact bytes even with SetEscapeHTML(false).
func canonicalSharedJSON(raw []byte) ([]byte, error) {
	v, err := sharedJSONValue(raw)
	if err != nil {
		return nil, err
	}
	return appendSharedJSON(nil, v), nil
}

func appendSharedJSON(out []byte, v any) []byte {
	switch value := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		out = append(out, '{')
		for i, key := range keys {
			if i > 0 {
				out = append(out, ',')
			}
			out = appendSharedString(out, key)
			out = append(out, ':')
			out = appendSharedJSON(out, value[key])
		}
		return append(out, '}')
	case []any:
		out = append(out, '[')
		for i, item := range value {
			if i > 0 {
				out = append(out, ',')
			}
			out = appendSharedJSON(out, item)
		}
		return append(out, ']')
	case string:
		return appendSharedString(out, value)
	case json.Number:
		n, _ := value.Int64()
		return strconv.AppendInt(out, n, 10)
	case bool:
		return strconv.AppendBool(out, value)
	default:
		return append(out, "null"...)
	}
}

func appendSharedString(out []byte, value string) []byte {
	out = append(out, '"')
	for _, r := range value {
		switch r {
		case '"', '\\':
			out = append(out, '\\', byte(r))
		case '\b':
			out = append(out, `\b`...)
		case '\f':
			out = append(out, `\f`...)
		case '\n':
			out = append(out, `\n`...)
		case '\r':
			out = append(out, `\r`...)
		case '\t':
			out = append(out, `\t`...)
		default:
			if r < 32 {
				const digits = "0123456789abcdef"
				out = append(out, '\\', 'u', '0', '0', digits[r>>4], digits[r&15])
			} else {
				out = utf8.AppendRune(out, r)
			}
		}
	}
	return append(out, '"')
}

func sharedHash(raw []byte) string {
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func sharedResultArguments(request mcpsdk.CallToolRequest, target any) error {
	raw, ok := request.GetRawArguments().(json.RawMessage)
	if !ok {
		// Re-encoding SDK values cannot recover duplicate keys, invalid UTF-8
		// or a float coerced to an integer. Only original wire bytes are safe.
		return errSharedWire
	}
	return strictSharedJSON(raw, target)
}

// sharedResultWaitBody is separate from v12's resultWaitBody. Exact binding
// strings and session IDs never pass through the SDK's coercion or trimming.
// The API owns live checkout, consent and generation checks transactionally.
func sharedResultWaitBody(request mcpsdk.CallToolRequest, actualReceiver string) (string, map[string]any, error) {
	var args struct {
		TaskID       string              `json:"task_id"`
		On           string              `json:"on"`
		DisclosureID string              `json:"disclosure_id"`
		Binding      sharedResultBinding `json:"shared_result_binding"`
		SessionID    string              `json:"session_id"`
		TurnID       string              `json:"turn_id,omitempty"`
		Note         string              `json:"note,omitempty"`
	}
	if err := sharedResultArguments(request, &args); err != nil {
		return "", nil, errSharedWire
	}
	// Null optional strings would otherwise be silently decoded as empty by
	// encoding/json. Null is never a substitute for an omitted field here.
	var values map[string]any
	if err := sharedResultArguments(request, &values); err != nil || !sharedWaitRule.check(values) {
		return "", nil, errSharedWire
	}
	for _, key := range []string{"task_id", "on", "disclosure_id", "session_id", "turn_id", "note"} {
		if v, exists := values[key]; exists {
			if _, ok := v.(string); !ok {
				return "", nil, errSharedWire
			}
		}
	}
	if args.On != "shared_result" || !namedResultUUID(args.TaskID) || !namedResultUUID(args.DisclosureID) ||
		!args.Binding.valid() || strings.EqualFold(args.TaskID, args.Binding.SourceTaskID) ||
		actualReceiver == "" || args.Binding.ReceiverID != actualReceiver ||
		strings.TrimSpace(args.SessionID) == "" || utf8.RuneCountInString(args.SessionID) > 200 ||
		utf8.RuneCountInString(args.TurnID) > 200 || utf8.RuneCountInString(args.Note) > 4096 {
		return "", nil, errSharedWire
	}
	body := map[string]any{
		"on": args.On, "disclosure_id": args.DisclosureID, "shared_result_binding": args.Binding,
		"session_id": args.SessionID,
	}
	for _, key := range []string{"turn_id", "note"} {
		if value, exists := values[key]; exists {
			body[key] = value
		}
	}
	return args.TaskID, body, nil
}
