package v1

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"unicode"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"github.com/go-playground/validator/v10"

	"tide/internal/i18n"
	"tide/internal/server/api/errcode"
	"tide/internal/validate"
)

// Request bodies are structs with `json`, `binding` (validator/v10) and
// `label` tags. bindJSON decodes strictly, trims strings via Normalize, runs
// tag rules, then the struct's own Validate for rules that need context
// (password policy, confirm match). All field errors come back at once.

type normalizer interface{ Normalize() }

type checker interface{ Check() error }

var registerOnce sync.Once

func validatorEngine() *validator.Validate {
	v := binding.Validator.Engine().(*validator.Validate)
	registerOnce.Do(func() {
		// Field names in errors are "jsonName|label" so we can build both the
		// JSON path and a human message.
		v.RegisterTagNameFunc(func(f reflect.StructField) string {
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "-" {
				return ""
			}
			if name == "" {
				name = f.Name
			}
			return name + "|" + f.Tag.Get("label")
		})
	})
	return v
}

// bindJSON returns an *errcode.Error (BadRequest or ValidationFailed) on failure.
func bindJSON(c *gin.Context, req any) error {
	// Read whole: the duplicate check needs a second pass. The size is
	// already capped by the CSRF middleware, which wraps every unsafe method.
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errcode.NewKey(errcode.BadRequest, "b.bodyTooBig")
		}
		return errcode.WrapKey(errcode.BadRequest, err, "b.jsonUnparsable")
	}
	if k, dup := duplicateKey(body); dup {
		// The name is the client's own text echoed back; a short one is
		// enough to find it.
		if r := []rune(k); len(r) > 64 {
			k = string(r[:64]) + "…"
		}
		return errcode.NewKey(errcode.BadRequest, "b.jsonDuplicateField", k)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(req); err != nil {
		switch {
		case errors.Is(err, io.EOF):
			return errcode.NewKey(errcode.BadRequest, "b.bodyEmpty")
		default:
			k, a := jsonErrorText(err)
			return errcode.WrapKey(errcode.BadRequest, err, k, a...)
		}
	}
	if dec.More() {
		return errcode.NewKey(errcode.BadRequest, "b.oneObject")
	}
	if n, ok := req.(normalizer); ok {
		n.Normalize()
	}
	var fields []errcode.FieldError
	if isStruct(req) {
		if err := validatorEngine().Struct(req); err != nil {
			var ves validator.ValidationErrors
			if !errors.As(err, &ves) {
				return errcode.Wrap(errcode.BadRequest, err, "")
			}
			for _, fe := range ves {
				fields = append(fields, translate(fe))
			}
		}
	}
	if ch, ok := req.(checker); ok {
		if err := ch.Check(); err != nil {
			var ves validate.Errors
			if !errors.As(err, &ves) {
				return err
			}
			seen := map[string]bool{}
			for _, f := range fields {
				seen[f.Field] = true
			}
			for _, f := range ves {
				if !seen[f.Field] { // tag rule already reported this field
					fields = append(fields, errcode.FieldError{Field: f.Field, Msg: f.Message, Key: f.Key, Args: f.Args})
				}
			}
		}
	}
	if len(fields) > 0 {
		return errcode.Invalid(fields...)
	}
	return nil
}

// duplicateKey finds a name that repeats within one JSON object.
//
// encoding/json keeps the last of two equal names and matches them to fields
// without regard to case, so {"env":"dev","Env":"qa"} decodes as qa. A client
// that pastes values into a JSON string — a shell pipeline, say — can then be
// made to send a field it never meant to, and the last one silently wins.
// Names are compared folded, the way the decoder matches them. That is right
// only because no request body carries a map, where "App" and "app" would be
// two honest keys; a request type that adds one needs exact comparison there.
//
// Malformed input is not reported here: the decode that follows says what is
// wrong with it, in the same words as before.
func duplicateKey(body []byte) (string, bool) {
	type frame struct {
		seen    map[string]bool // nil for an array
		wantKey bool
	}
	var stack []*frame
	// valueDone is called when a value ends; in an object the next string is
	// a name again.
	valueDone := func() {
		if n := len(stack); n > 0 && stack[n-1].seen != nil {
			stack[n-1].wantKey = true
		}
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", false
		}
		switch v := tok.(type) {
		case json.Delim:
			switch v {
			case '{':
				stack = append(stack, &frame{seen: map[string]bool{}, wantKey: true})
			case '[':
				stack = append(stack, &frame{})
			default:
				if len(stack) == 0 {
					return "", false
				}
				stack = stack[:len(stack)-1]
				valueDone()
			}
		case string:
			if n := len(stack); n > 0 && stack[n-1].seen != nil && stack[n-1].wantKey {
				top := stack[n-1]
				k := foldName(v)
				if top.seen[k] {
					return v, true
				}
				top.seen[k] = true
				top.wantKey = false
				continue
			}
			valueDone()
		default:
			valueDone()
		}
	}
}

// foldName maps every rune to the smallest one it case-folds with, so two
// names are equal here exactly when strings.EqualFold says so — the same
// equivalence encoding/json uses to match a name to a field.
func foldName(s string) string {
	var b strings.Builder
	for _, r := range s {
		low := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			low = min(low, f)
		}
		b.WriteRune(low)
	}
	return b.String()
}

// jsonErrorText names what is wrong with the body, as a key and its
// arguments so the reason renders in the reader's language.
func jsonErrorText(err error) (i18n.Key, []any) {
	var te *json.UnmarshalTypeError
	var maxErr *http.MaxBytesError
	switch {
	case errors.As(err, &te):
		return "b.jsonWrongType", []any{te.Field}
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		return "b.jsonUnknownField", []any{strings.Trim(strings.TrimPrefix(err.Error(), "json: unknown field "), `"`)}
	case errors.As(err, &maxErr):
		return "b.bodyTooBig", nil
	}
	return "b.jsonUnparsable", nil
}

// translate turns a validator error into a field error carrying a catalog
// key: the label comes from the struct's `label` tag, which holds a key too,
// so the sentence and the noun inside it render in one language at the edge.
func translate(fe validator.FieldError) errcode.FieldError {
	path, label := fieldPath(fe.Namespace())
	l := i18n.Key("label." + label)
	if label == "" {
		l = "b.thisField"
	}
	p := fe.Param()
	key := i18n.Key("b.format")
	args := []any{l}
	slice := fe.Kind() == reflect.Slice
	switch fe.Tag() {
	case "required":
		key = "b.required"
	case "max":
		key, args = pick(slice, "b.maxItems", "b.maxChars"), []any{l, p}
	case "min":
		key, args = pick(slice, "b.minItems", "b.minChars"), []any{l, p}
	case "gte":
		key, args = "b.gte", []any{l, p}
	case "lte":
		key, args = "b.lte", []any{l, p}
	case "oneof":
		key, args = "b.oneof", []any{l, strings.ReplaceAll(p, " ", " / ")}
	case "unique":
		key = "b.unique"
	}
	return errcode.FieldError{Field: path, Key: key, Args: args}
}

func pick(slice bool, forSlice, forScalar i18n.Key) i18n.Key {
	if slice {
		return forSlice
	}
	return forScalar
}

// fieldPath converts "loginReq.items[0].kargoUrl|kargoUrl" style namespaces
// into ("items.0.kargoUrl", "kargoUrl"). The label is a catalog key's last
// segment, not the whole key, so that it never contains a dot and cannot be
// mistaken for a step in the field path.
func fieldPath(ns string) (string, string) {
	parts := strings.Split(ns, ".")
	if len(parts) > 1 {
		parts = parts[1:] // drop the struct type name
	}
	var out []string
	label := ""
	for _, part := range parts {
		name, l, _ := strings.Cut(part, "|")
		idx := ""
		if i := strings.Index(l, "["); i >= 0 {
			l, idx = l[:i], l[i:]
		}
		if i := strings.Index(name, "["); i >= 0 {
			name, idx = name[:i], name[i:]
		}
		out = append(out, name)
		if idx != "" {
			out = append(out, strings.Trim(idx, "[]"))
		}
		label = l
	}
	return strings.Join(out, "."), label
}

func trim(ps ...*string) {
	for _, p := range ps {
		*p = strings.TrimSpace(*p)
	}
}

func isStruct(v any) bool {
	t := reflect.TypeOf(v)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t != nil && t.Kind() == reflect.Struct
}
