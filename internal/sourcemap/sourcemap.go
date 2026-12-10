// Package sourcemap decodes Source Map v3 payloads with the standard library
// only, and resolves one generated position to its original one (R2-4).
//
// Nothing here talks to a store or a template: the decoder is pure, so the
// resolution rule is a unit test rather than an HTTP fixture.
package sourcemap

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
)

// contextRadius is how many source lines either side of the mapped line the
// decoder returns. Two is what a stack frame needs to be readable.
const contextRadius = 2

// Raw is the on-the-wire v3 document. Only the fields this server reads are
// declared; a producer's extra keys are ignored, not refused.
type Raw struct {
	Version        int      `json:"version"`
	File           string   `json:"file"`
	Sources        []string `json:"sources"`
	SourcesContent []string `json:"sourcesContent"`
	Names          []string `json:"names"`
	Mappings       string   `json:"mappings"`
}

// Segment is one decoded mapping: a generated position and the original one it
// stands for. Source and Name are indexes, -1 when the segment carries none.
type Segment struct {
	Line, Col         int
	Source            int
	OrigLine, OrigCol int
	Name              int
}

// Map is a decoded source map.
type Map struct {
	File     string
	Sources  []string
	segments []Segment
	contents []string
	names    []string
}

// ContextLine is one line of the bundled original source.
type ContextLine struct {
	N    int
	Text string
	Hit  bool
}

// Resolved is what one generated position maps to.
type Resolved struct {
	File    string
	Line    int
	Col     int
	Func    string
	Context []ContextLine
}

// Parse decodes a v3 map. A map that is not version 3, carries no mappings, or
// whose mappings do not decode is refused with a reason rather than a panic.
func Parse(data []byte) (*Map, error) {
	var raw Raw
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("sourcemap: %w", err)
	}
	if raw.Version != 3 {
		return nil, fmt.Errorf("sourcemap: version %d is not supported", raw.Version)
	}
	if raw.Mappings == "" {
		return nil, errors.New("sourcemap: no mappings")
	}
	m := &Map{File: raw.File, Sources: raw.Sources, contents: raw.SourcesContent, names: raw.Names}
	if err := m.decode(raw.Mappings); err != nil {
		return nil, err
	}
	return m, nil
}

// decode walks the mappings string: lines separated by ';', segments by ','.
// Each segment carries 1, 4 or 5 VLQ fields, and every field after the first is
// a delta against the previous segment, per the v3 specification.
func (m *Map) decode(mappings string) error {
	var srcIdx, origLine, origCol, nameIdx int
	for lineNo, line := range strings.Split(mappings, ";") {
		if line == "" {
			continue
		}
		genCol := 0
		for _, field := range strings.Split(line, ",") {
			if field == "" {
				continue
			}
			values, err := decodeSegment(field)
			if err != nil {
				return fmt.Errorf("sourcemap: line %d: %w", lineNo, err)
			}
			genCol += values[0]
			seg := Segment{Line: lineNo, Col: genCol, Source: -1, Name: -1}
			if len(values) >= 4 {
				srcIdx += values[1]
				origLine += values[2]
				origCol += values[3]
				seg.Source, seg.OrigLine, seg.OrigCol = srcIdx, origLine, origCol
			}
			if len(values) == 5 {
				nameIdx += values[4]
				seg.Name = nameIdx
			}
			m.segments = append(m.segments, seg)
		}
	}
	sort.Slice(m.segments, func(i, j int) bool {
		if m.segments[i].Line != m.segments[j].Line {
			return m.segments[i].Line < m.segments[j].Line
		}
		return m.segments[i].Col < m.segments[j].Col
	})
	return nil
}

// decodeSegment decodes one comma-free segment into its field values.
func decodeSegment(field string) ([]int, error) {
	values := make([]int, 0, 5)
	for i := 0; i < len(field); {
		v, next, ok := decodeVLQ(field, i)
		if !ok {
			return nil, fmt.Errorf("bad VLQ at %q", field[i:])
		}
		values = append(values, v)
		i = next
	}
	if n := len(values); n != 1 && n != 4 && n != 5 {
		return nil, fmt.Errorf("segment has %d fields, want 1, 4 or 5", n)
	}
	return values, nil
}

const base64Digits = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

// decodeVLQ reads one base64-VLQ value starting at i and returns it with the
// index just past it. The low bit of the first digit is the sign.
func decodeVLQ(s string, i int) (value, next int, ok bool) {
	var result, shift int
	for {
		if i >= len(s) {
			return 0, i, false
		}
		digit := strings.IndexByte(base64Digits, s[i])
		if digit < 0 {
			return 0, i, false
		}
		i++
		result += (digit & 31) << shift
		if digit&32 == 0 {
			break
		}
		shift += 5
		if shift > 60 {
			return 0, i, false
		}
	}
	neg := result&1 == 1
	result >>= 1
	if neg {
		result = -result
	}
	return result, i, true
}

// Resolve maps one generated position to its original one. The rule is the
// specification's: the nearest segment at or before the column on the same line.
func (m *Map) Resolve(line, col int) (Resolved, bool) {
	if m == nil || len(m.segments) == 0 {
		return Resolved{}, false
	}
	// Sort key over (line, col): find the first segment past the wanted position.
	i := sort.Search(len(m.segments), func(i int) bool {
		s := m.segments[i]
		if s.Line != line {
			return s.Line > line
		}
		return s.Col > col
	})
	if i == 0 {
		return Resolved{}, false
	}
	seg := m.segments[i-1]
	if seg.Line != line || seg.Source < 0 || seg.Source >= len(m.Sources) {
		return Resolved{}, false
	}
	out := Resolved{File: m.Sources[seg.Source], Line: seg.OrigLine + 1, Col: seg.OrigCol + 1}
	if seg.Name >= 0 && seg.Name < len(m.names) {
		out.Func = m.names[seg.Name]
	}
	out.Context = m.contextFor(seg.Source, out.Line)
	return out, true
}

// contextFor returns the ±2 source lines around one 1-based line, when the map
// bundles its sources.
func (m *Map) contextFor(source, line int) []ContextLine {
	if source < 0 || source >= len(m.contents) {
		return nil
	}
	text := m.contents[source]
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if line < 1 || line > len(lines) {
		return nil
	}
	lo := line - contextRadius
	if lo < 1 {
		lo = 1
	}
	hi := line + contextRadius
	if hi > len(lines) {
		hi = len(lines)
	}
	out := make([]ContextLine, 0, hi-lo+1)
	for n := lo; n <= hi; n++ {
		out = append(out, ContextLine{N: n, Text: lines[n-1], Hit: n == line})
	}
	return out
}

// NormalizeFilename reduces an uploaded or referenced filename to one canonical
// path: no scheme, host, query, fragment, leading slash or traversal. It is the
// same function on both sides of the lookup, so a map stored under
// "/assets/app.js" is found by a frame that names the same file.
func NormalizeFilename(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("sourcemap: empty filename")
	}
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
		if j := strings.Index(s, "/"); j >= 0 {
			s = s[j:]
		} else {
			s = ""
		}
	}
	s = strings.TrimLeft(s, "/")
	clean := path.Clean(s)
	switch {
	case clean == "" || clean == ".":
		return "", errors.New("sourcemap: empty filename")
	case clean == ".." || strings.HasPrefix(clean, "../"):
		return "", errors.New("sourcemap: filename escapes its root")
	}
	return clean, nil
}
