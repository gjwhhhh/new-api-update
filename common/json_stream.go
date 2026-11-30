package common

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

// JSONStream reads one JSON value without retaining skipped fields. String
// limits apply to decoded bytes; oversized strings are consumed and flagged.
// It is used by request guards and audit summaries over disk-backed bodies.
type JSONStream struct {
	reader *bufio.Reader
	depth  int
}

var errJSONStreamSyntax = errors.New("invalid JSON stream")

func NewJSONStream(reader io.Reader) *JSONStream {
	return &JSONStream{reader: bufio.NewReader(reader)}
}

func (s *JSONStream) Kind() (byte, error) {
	for {
		b, err := s.reader.ReadByte()
		if err != nil {
			return 0, err
		}
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			continue
		}
		return b, s.reader.UnreadByte()
	}
}

func (s *JSONStream) consume(want byte) error {
	b, err := s.Kind()
	if err != nil {
		return err
	}
	if b != want {
		return errJSONStreamSyntax
	}
	_, err = s.reader.ReadByte()
	return err
}

// Object visits each member in order. The callback must consume its value.
// Keys too long to match ordinary protocol fields are reported as empty.
func (s *JSONStream) Object(visit func(string) error) error {
	return s.container('{', '}', func() error {
		key, truncated, err := s.String(256)
		if err != nil {
			return err
		}
		if err := s.consume(':'); err != nil {
			return err
		}
		if truncated {
			key = ""
		}
		return visit(key)
	})
}

// Array visits elements in order. The callback must consume one element.
func (s *JSONStream) Array(visit func() error) error {
	return s.container('[', ']', visit)
}

func (s *JSONStream) container(open, close byte, visit func() error) error {
	if s.depth >= 10000 {
		return errJSONStreamSyntax
	}
	if err := s.consume(open); err != nil {
		return err
	}
	s.depth++
	defer func() { s.depth-- }()
	b, err := s.Kind()
	if err != nil {
		return err
	}
	if b == close {
		return s.consume(close)
	}
	for {
		if err := visit(); err != nil {
			return err
		}
		b, err = s.Kind()
		if err != nil {
			return err
		}
		if b == close {
			return s.consume(close)
		}
		if err := s.consume(','); err != nil {
			return err
		}
	}
}

func (s *JSONStream) String(limit int) (string, bool, error) {
	if err := s.consume('"'); err != nil {
		return "", false, err
	}
	// Six encoded bytes can represent one decoded byte (e.g. \u0061).
	// Retain complete escapes so the bounded prefix remains valid JSON.
	raw := []byte{'"'}
	truncated := false
	for {
		b, err := s.reader.ReadByte()
		if err != nil {
			return "", false, err
		}
		if b == '"' {
			break
		}
		var unit [6]byte
		unit[0] = b
		n := 1
		if b < 0x20 {
			return "", false, errJSONStreamSyntax
		}
		if b == '\\' {
			unit[1], err = s.reader.ReadByte()
			if err != nil {
				return "", false, err
			}
			n = 2
			switch unit[1] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				n = 6
				if _, err := io.ReadFull(s.reader, unit[2:]); err != nil {
					return "", false, err
				}
				for _, h := range unit[2:] {
					if !(h >= '0' && h <= '9' || h >= 'a' && h <= 'f' || h >= 'A' && h <= 'F') {
						return "", false, errJSONStreamSyntax
					}
				}
			default:
				return "", false, errJSONStreamSyntax
			}
		}
		if !truncated && len(raw)+n <= 6*limit+1 {
			raw = append(raw, unit[:n]...)
		} else {
			truncated = true
		}
	}
	if limit == 0 {
		return "", truncated, nil
	}
	raw = append(raw, '"')
	var value string
	if err := Unmarshal(raw, &value); err != nil {
		return "", false, err
	}
	if len(value) > limit {
		end := limit
		for end > 0 && !utf8.RuneStart(value[end]) {
			end--
		}
		value, truncated = value[:end], true
	}
	return value, truncated, nil
}

func (s *JSONStream) Skip() error {
	b, err := s.Kind()
	if err != nil {
		return err
	}
	switch b {
	case '{':
		return s.Object(func(string) error { return s.Skip() })
	case '[':
		return s.Array(s.Skip)
	case '"':
		_, _, err := s.String(0)
		return err
	case 't', 'f', 'n':
		literal := "null"
		if b == 't' {
			literal = "true"
		} else if b == 'f' {
			literal = "false"
		}
		for i := range len(literal) {
			got, err := s.reader.ReadByte()
			if err != nil {
				return err
			}
			if got != literal[i] {
				return errJSONStreamSyntax
			}
		}
		return nil
	default:
		_, _, err := s.Number(0)
		return err
	}
}

// Number consumes a JSON number and retains at most limit bytes of its spelling.
func (s *JSONStream) Number(limit int) (string, bool, error) {
	// Track the JSON number grammar without buffering arbitrarily long digits.
	state := byte('s')
	var value strings.Builder
	truncated := false
	for {
		b, err := s.reader.ReadByte()
		if err != nil && err != io.EOF {
			return "", false, err
		}
		if err == io.EOF || strings.ContainsRune(" \t\r\n,]}", rune(b)) {
			if err == nil {
				_ = s.reader.UnreadByte()
			}
			if state == 'z' || state == 'i' || state == 'f' || state == 'e' {
				return value.String(), truncated, nil
			}
			return "", false, errJSONStreamSyntax
		}
		if value.Len() < limit {
			value.WriteByte(b)
		} else {
			truncated = true
		}
		switch {
		case b == '-' && state == 's':
			state = 'm'
		case b == '0' && (state == 's' || state == 'm'):
			state = 'z'
		case b >= '1' && b <= '9' && (state == 's' || state == 'm'):
			state = 'i'
		case b >= '0' && b <= '9' && (state == 'i' || state == 'f' || state == 'e'):
		case b == '.' && (state == 'z' || state == 'i'):
			state = 'd'
		case b >= '0' && b <= '9' && state == 'd':
			state = 'f'
		case (b == 'e' || b == 'E') && (state == 'z' || state == 'i' || state == 'f'):
			state = 'x'
		case (b == '+' || b == '-') && state == 'x':
			state = 'p'
		case b >= '0' && b <= '9' && (state == 'x' || state == 'p'):
			state = 'e'
		default:
			return "", false, errJSONStreamSyntax
		}
	}
}

// End rejects a second value or trailing non-whitespace after the root value.
func (s *JSONStream) End() error {
	_, err := s.Kind()
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	return errJSONStreamSyntax
}
