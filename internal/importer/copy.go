package importer

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"strconv"

	"mb-server/internal/schema"
)

// parseRows converts lines of PostgreSQL COPY text into a flat list of values,
// one per stored column, ready to be bound to an INSERT.
func parseRows(t *schema.Table, stored int, text []byte) ([]any, error) {
	args := make([]any, 0, bytes.Count(text, []byte{'\n'})*stored)
	for len(text) > 0 {
		line := text
		if i := bytes.IndexByte(text, '\n'); i >= 0 {
			line, text = text[:i], text[i+1:]
		} else {
			text = nil
		}
		if len(line) == 0 || string(line) == `\.` {
			continue
		}
		rest, more := line, true
		skip, first := false, len(args)
		for _, c := range t.Columns {
			if !more {
				return nil, fmt.Errorf("%s: row has too few columns: %.200q", t.Name, line)
			}
			var field []byte
			field, rest, more = bytes.Cut(rest, []byte{'\t'})
			if c.Kind == schema.Ignore {
				continue
			}
			v, err := parseField(c.Kind, field)
			if err != nil {
				return nil, fmt.Errorf("%s.%s: %w", t.Name, c.Name, err)
			}
			skip = skip || c.Required && v == nil
			args = append(args, v)
		}
		if more {
			return nil, fmt.Errorf("%s: row has too many columns: %.200q", t.Name, line)
		}
		if skip {
			args = args[:first]
		}
	}
	return args, nil
}

func parseField(kind byte, f []byte) (any, error) {
	if string(f) == `\N` {
		return nil, nil
	}
	switch kind {
	case schema.Int:
		return strconv.ParseInt(string(f), 10, 64)
	case schema.Bool:
		switch string(f) {
		case "t":
			return int64(1), nil
		case "f":
			return int64(0), nil
		}
		return nil, fmt.Errorf("bad boolean %q", f)
	case schema.UUID:
		id, err := ParseUUID(string(f))
		if err != nil {
			return nil, err
		}
		return id, nil
	case schema.Array:
		if len(f) < 2 || f[0] != '{' || f[len(f)-1] != '}' {
			return nil, fmt.Errorf("bad array %q", f)
		}
		return string(f[1 : len(f)-1]), nil
	}
	return Unescape(f), nil
}

// ParseUUID turns the dashed form into its 16 bytes.
func ParseUUID(s string) ([]byte, error) {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return nil, fmt.Errorf("bad UUID %q", s)
	}
	b, err := hex.DecodeString(s[:8] + s[9:13] + s[14:18] + s[19:23] + s[24:])
	if err != nil {
		return nil, fmt.Errorf("bad UUID %q", s)
	}
	return b, nil
}

// Unescape reads the backslashes of a COPY field.
func Unescape(f []byte) string {
	if bytes.IndexByte(f, '\\') < 0 {
		return string(f)
	}
	out := make([]byte, 0, len(f))
	for i := 0; i < len(f); i++ {
		c := f[i]
		if c == '\\' && i+1 < len(f) {
			i++
			switch c = f[i]; c {
			case 'b':
				c = '\b'
			case 'f':
				c = '\f'
			case 'n':
				c = '\n'
			case 'r':
				c = '\r'
			case 't':
				c = '\t'
			case 'v':
				c = '\v'
			}
		}
		out = append(out, c)
	}
	return string(out)
}
