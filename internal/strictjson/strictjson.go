// Package strictjson provides a strict RFC 8259 UTF-8 JSON parser and a bounded
// regular-file reader that refuses symlinks and non-regular files.
package strictjson

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf16"
	"unicode/utf8"
)

// MaxDepth is the maximum permitted container nesting depth for parsed JSON.
const MaxDepth = 16

var (
	// ErrMalformedJSON is the umbrella sentinel wrapped by all JSON parse errors.
	ErrMalformedJSON = errors.New("malformed JSON")
	// ErrUTF8BOM indicates a forbidden leading UTF-8 byte-order mark.
	ErrUTF8BOM = errors.New("unexpected UTF-8 BOM")
	// ErrInvalidUTF8 indicates invalid UTF-8 bytes in the input.
	ErrInvalidUTF8 = errors.New("invalid UTF-8 sequence")
	// ErrMaxDepth indicates container nesting exceeded MaxDepth.
	ErrMaxDepth = errors.New("nesting depth exceeds limit")
	// ErrDuplicateKey indicates a JSON object contained duplicate decoded keys.
	ErrDuplicateKey = errors.New("duplicate object key")
	// ErrTrailingData indicates unexpected non-whitespace bytes after the root value.
	ErrTrailingData = errors.New("trailing data after JSON value")

	// ErrNotRegularFile indicates the target path is not a regular file.
	ErrNotRegularFile = errors.New("not a regular file")
	// ErrSymlink indicates the target path is a symbolic link.
	ErrSymlink = errors.New("symbolic link not permitted")
	// ErrFileTooLarge indicates the file exceeds the configured byte limit.
	ErrFileTooLarge = errors.New("file exceeds size limit")
)

// Kind identifies the JSON value type parsed by Parse.
type Kind int

const (
	KindNull Kind = iota
	KindBool
	KindInt64
	KindFloat64
	KindString
	KindArray
	KindObject
)

// String returns the human-readable name of a Kind.
func (k Kind) String() string {
	switch k {
	case KindNull:
		return "null"
	case KindBool:
		return "bool"
	case KindInt64:
		return "int64"
	case KindFloat64:
		return "number"
	case KindString:
		return "string"
	case KindArray:
		return "array"
	case KindObject:
		return "object"
	default:
		return "unknown"
	}
}

// Value represents a strictly parsed RFC 8259 JSON value preserving exact
// distinction between int64 integers, non-int64 numbers, and booleans.
type Value struct {
	kind        Kind
	boolVal     bool
	intVal      int64
	floatVal    float64
	floatFinite bool
	rawNum      string
	strVal      string
	arrVal      []Value
	objVal      map[string]Value
}

// Kind returns the value's parsed JSON kind.
func (v Value) Kind() Kind { return v.kind }

// IsNull reports whether the value is JSON null.
func (v Value) IsNull() bool { return v.kind == KindNull }

// Bool returns the boolean value if v is KindBool.
func (v Value) Bool() (bool, bool) {
	if v.kind != KindBool {
		return false, false
	}
	return v.boolVal, true
}

// Int64 returns the exact integer if v had no fraction or exponent and fit in int64.
func (v Value) Int64() (int64, bool) {
	if v.kind != KindInt64 {
		return 0, false
	}
	return v.intVal, true
}

// Float64 returns a finite float64 for either KindInt64 or finite KindFloat64 values.
func (v Value) Float64() (float64, bool) {
	switch v.kind {
	case KindInt64:
		return float64(v.intVal), true
	case KindFloat64:
		if !v.floatFinite {
			return 0, false
		}
		return v.floatVal, true
	default:
		return 0, false
	}
}

// RawNumber returns the raw numeric token for any JSON number value.
func (v Value) RawNumber() (string, bool) {
	if v.kind != KindInt64 && v.kind != KindFloat64 {
		return "", false
	}
	return v.rawNum, true
}

// String returns the decoded UTF-8 string if v is KindString.
func (v Value) String() (string, bool) {
	if v.kind != KindString {
		return "", false
	}
	return v.strVal, true
}

// Array returns the slice of elements if v is KindArray.
func (v Value) Array() ([]Value, bool) {
	if v.kind != KindArray {
		return nil, false
	}
	return v.arrVal, true
}

// Object returns the member map keyed by exact decoded UTF-8 bytes if v is KindObject.
func (v Value) Object() (map[string]Value, bool) {
	if v.kind != KindObject {
		return nil, false
	}
	return v.objVal, true
}

// Parse strictly parses a single RFC 8259 UTF-8 JSON value from data.
func Parse(data []byte) (Value, error) {
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		return Value{}, fmt.Errorf("%w: %w", ErrMalformedJSON, ErrUTF8BOM)
	}
	if !utf8.Valid(data) {
		return Value{}, fmt.Errorf("%w: %w", ErrMalformedJSON, ErrInvalidUTF8)
	}

	p := parser{data: data}
	p.skipWhitespace()
	val, err := p.parseValue()
	if err != nil {
		return Value{}, err
	}
	p.skipWhitespace()
	if p.pos != len(p.data) {
		return Value{}, fmt.Errorf("%w: %w", ErrMalformedJSON, ErrTrailingData)
	}
	return val, nil
}

// ReadRegularFileBounded opens path without following symlinks, verifies it is a
// regular file, and reads at most maxBytes bytes.
func ReadRegularFileBounded(path string, maxBytes int64) ([]byte, error) {
	if path == "" {
		return nil, fmt.Errorf("empty file path")
	}
	if maxBytes < 0 {
		return nil, fmt.Errorf("negative byte limit %d", maxBytes)
	}

	// O_NONBLOCK prevents open(2) from hanging on a FIFO before fstat rejects it.
	flags := syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC | syscall.O_NONBLOCK
	fd, err := syscall.Open(path, flags, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%w: %w", ErrNotRegularFile, ErrSymlink)
		}
		return nil, err
	}

	f := os.NewFile(uintptr(fd), path)
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: mode %s", ErrNotRegularFile, info.Mode().Type())
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("%w: %d > %d", ErrFileTooLarge, info.Size(), maxBytes)
	}

	limit := maxBytes
	if maxBytes < math.MaxInt64 {
		limit = maxBytes + 1
	}
	buf, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, err
	}
	if int64(len(buf)) > maxBytes {
		return nil, fmt.Errorf("%w: exceeded %d bytes", ErrFileTooLarge, maxBytes)
	}
	return buf, nil
}

type parser struct {
	data  []byte
	pos   int
	depth int
}

func (p *parser) skipWhitespace() {
	for p.pos < len(p.data) {
		switch p.data[p.pos] {
		case 0x20, 0x09, 0x0A, 0x0D:
			p.pos++
		default:
			return
		}
	}
}

func (p *parser) parseValue() (Value, error) {
	if p.pos >= len(p.data) {
		return Value{}, fmt.Errorf("%w: unexpected end of input", ErrMalformedJSON)
	}
	switch b := p.data[p.pos]; {
	case b == '{':
		return p.parseObject()
	case b == '[':
		return p.parseArray()
	case b == '"':
		s, err := p.parseString()
		if err != nil {
			return Value{}, err
		}
		return Value{kind: KindString, strVal: s}, nil
	case b == 't':
		if err := p.consumeLiteral("true"); err != nil {
			return Value{}, err
		}
		return Value{kind: KindBool, boolVal: true}, nil
	case b == 'f':
		if err := p.consumeLiteral("false"); err != nil {
			return Value{}, err
		}
		return Value{kind: KindBool, boolVal: false}, nil
	case b == 'n':
		if err := p.consumeLiteral("null"); err != nil {
			return Value{}, err
		}
		return Value{kind: KindNull}, nil
	case b == '-' || (b >= '0' && b <= '9'):
		return p.parseNumber()
	default:
		return Value{}, fmt.Errorf("%w: unexpected byte 0x%02x", ErrMalformedJSON, b)
	}
}

func (p *parser) parseObject() (Value, error) {
	p.depth++
	if p.depth > MaxDepth {
		return Value{}, fmt.Errorf("%w: %w", ErrMalformedJSON, ErrMaxDepth)
	}
	defer func() { p.depth-- }()

	p.pos++ // '{'
	p.skipWhitespace()

	obj := make(map[string]Value)
	if p.pos < len(p.data) && p.data[p.pos] == '}' {
		p.pos++
		return Value{kind: KindObject, objVal: obj}, nil
	}

	for {
		if p.pos >= len(p.data) || p.data[p.pos] != '"' {
			return Value{}, fmt.Errorf("%w: expected object key string", ErrMalformedJSON)
		}
		key, err := p.parseString()
		if err != nil {
			return Value{}, err
		}
		if _, exists := obj[key]; exists {
			return Value{}, fmt.Errorf("%w: %w", ErrMalformedJSON, ErrDuplicateKey)
		}
		p.skipWhitespace()
		if p.pos >= len(p.data) || p.data[p.pos] != ':' {
			return Value{}, fmt.Errorf("%w: expected ':' after object key", ErrMalformedJSON)
		}
		p.pos++
		p.skipWhitespace()

		val, err := p.parseValue()
		if err != nil {
			return Value{}, err
		}
		obj[key] = val
		p.skipWhitespace()

		if p.pos >= len(p.data) {
			return Value{}, fmt.Errorf("%w: unterminated object", ErrMalformedJSON)
		}
		switch p.data[p.pos] {
		case ',':
			p.pos++
			p.skipWhitespace()
		case '}':
			p.pos++
			return Value{kind: KindObject, objVal: obj}, nil
		default:
			return Value{}, fmt.Errorf("%w: expected ',' or '}' in object", ErrMalformedJSON)
		}
	}
}

func (p *parser) parseArray() (Value, error) {
	p.depth++
	if p.depth > MaxDepth {
		return Value{}, fmt.Errorf("%w: %w", ErrMalformedJSON, ErrMaxDepth)
	}
	defer func() { p.depth-- }()

	p.pos++ // '['
	p.skipWhitespace()

	items := make([]Value, 0)
	if p.pos < len(p.data) && p.data[p.pos] == ']' {
		p.pos++
		return Value{kind: KindArray, arrVal: items}, nil
	}

	for {
		val, err := p.parseValue()
		if err != nil {
			return Value{}, err
		}
		items = append(items, val)
		p.skipWhitespace()

		if p.pos >= len(p.data) {
			return Value{}, fmt.Errorf("%w: unterminated array", ErrMalformedJSON)
		}
		switch p.data[p.pos] {
		case ',':
			p.pos++
			p.skipWhitespace()
		case ']':
			p.pos++
			return Value{kind: KindArray, arrVal: items}, nil
		default:
			return Value{}, fmt.Errorf("%w: expected ',' or ']' in array", ErrMalformedJSON)
		}
	}
}

func (p *parser) parseString() (string, error) {
	p.pos++ // opening '"'
	var b strings.Builder
	chunkStart := p.pos

	for p.pos < len(p.data) {
		ch := p.data[p.pos]
		if ch == '"' {
			if chunkStart < p.pos {
				b.Write(p.data[chunkStart:p.pos])
			}
			p.pos++
			return b.String(), nil
		}
		if ch < 0x20 {
			return "", fmt.Errorf("%w: unescaped control character 0x%02x", ErrMalformedJSON, ch)
		}
		if ch != '\\' {
			p.pos++
			continue
		}
		if chunkStart < p.pos {
			b.Write(p.data[chunkStart:p.pos])
		}
		if err := p.parseEscape(&b); err != nil {
			return "", err
		}
		chunkStart = p.pos
	}
	return "", fmt.Errorf("%w: unterminated string", ErrMalformedJSON)
}

func (p *parser) parseEscape(b *strings.Builder) error {
	p.pos++ // '\'
	if p.pos >= len(p.data) {
		return fmt.Errorf("%w: unterminated escape sequence", ErrMalformedJSON)
	}
	esc := p.data[p.pos]
	p.pos++

	switch esc {
	case '"', '\\', '/':
		b.WriteByte(esc)
	case 'b':
		b.WriteByte(0x08)
	case 'f':
		b.WriteByte(0x0C)
	case 'n':
		b.WriteByte('\n')
	case 'r':
		b.WriteByte('\r')
	case 't':
		b.WriteByte('\t')
	case 'u':
		return p.parseUnicodeEscape(b)
	default:
		return fmt.Errorf("%w: invalid escape \\%c", ErrMalformedJSON, esc)
	}
	return nil
}

func (p *parser) parseUnicodeEscape(b *strings.Builder) error {
	unit, err := p.parseHex4()
	if err != nil {
		return err
	}
	if utf16.IsSurrogate(rune(unit)) {
		if unit >= 0xDC00 {
			return fmt.Errorf("%w: unexpected low surrogate", ErrMalformedJSON)
		}
		if p.pos+1 >= len(p.data) || p.data[p.pos] != '\\' || p.data[p.pos+1] != 'u' {
			return fmt.Errorf("%w: lone high surrogate", ErrMalformedJSON)
		}
		p.pos += 2
		low, err := p.parseHex4()
		if err != nil {
			return err
		}
		if low < 0xDC00 || low > 0xDFFF {
			return fmt.Errorf("%w: invalid low surrogate", ErrMalformedJSON)
		}
		b.WriteRune(utf16.DecodeRune(rune(unit), rune(low)))
		return nil
	}
	b.WriteRune(rune(unit))
	return nil
}

func (p *parser) parseHex4() (uint16, error) {
	if p.pos+4 > len(p.data) {
		return 0, fmt.Errorf("%w: truncated \\u escape", ErrMalformedJSON)
	}
	var out uint16
	for i := 0; i < 4; i++ {
		c := p.data[p.pos+i]
		var digit uint16
		switch {
		case c >= '0' && c <= '9':
			digit = uint16(c - '0')
		case c >= 'A' && c <= 'F':
			digit = uint16(c-'A') + 10
		case c >= 'a' && c <= 'f':
			digit = uint16(c-'a') + 10
		default:
			return 0, fmt.Errorf("%w: invalid hex digit in \\u escape", ErrMalformedJSON)
		}
		out = (out << 4) | digit
	}
	p.pos += 4
	return out, nil
}

func (p *parser) parseNumber() (Value, error) {
	start := p.pos
	if p.data[p.pos] == '-' {
		p.pos++
		if p.pos >= len(p.data) {
			return Value{}, fmt.Errorf("%w: bare minus sign", ErrMalformedJSON)
		}
	}

	if p.data[p.pos] == '0' {
		p.pos++
		if p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			return Value{}, fmt.Errorf("%w: leading zero in number", ErrMalformedJSON)
		}
	} else if p.data[p.pos] >= '1' && p.data[p.pos] <= '9' {
		p.pos++
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
	} else {
		return Value{}, fmt.Errorf("%w: invalid number", ErrMalformedJSON)
	}

	hasFraction := false
	if p.pos < len(p.data) && p.data[p.pos] == '.' {
		hasFraction = true
		p.pos++
		if p.pos >= len(p.data) || p.data[p.pos] < '0' || p.data[p.pos] > '9' {
			return Value{}, fmt.Errorf("%w: missing fractional digits", ErrMalformedJSON)
		}
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
	}

	hasExponent := false
	if p.pos < len(p.data) && (p.data[p.pos] == 'e' || p.data[p.pos] == 'E') {
		hasExponent = true
		p.pos++
		if p.pos < len(p.data) && (p.data[p.pos] == '+' || p.data[p.pos] == '-') {
			p.pos++
		}
		if p.pos >= len(p.data) || p.data[p.pos] < '0' || p.data[p.pos] > '9' {
			return Value{}, fmt.Errorf("%w: missing exponent digits", ErrMalformedJSON)
		}
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
	}

	token := string(p.data[start:p.pos])
	if !hasFraction && !hasExponent {
		if iv, err := strconv.ParseInt(token, 10, 64); err == nil {
			return Value{kind: KindInt64, intVal: iv, rawNum: token}, nil
		}
	}

	fv, err := strconv.ParseFloat(token, 64)
	finite := err == nil && !math.IsNaN(fv) && !math.IsInf(fv, 0)
	return Value{
		kind:        KindFloat64,
		floatVal:    fv,
		floatFinite: finite,
		rawNum:      token,
	}, nil
}

func (p *parser) consumeLiteral(expected string) error {
	if p.pos+len(expected) > len(p.data) {
		return fmt.Errorf("%w: truncated literal", ErrMalformedJSON)
	}
	for i := 0; i < len(expected); i++ {
		if p.data[p.pos+i] != expected[i] {
			return fmt.Errorf("%w: invalid literal", ErrMalformedJSON)
		}
	}
	p.pos += len(expected)
	return nil
}
