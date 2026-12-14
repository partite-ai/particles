package particletest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// sourceMap maps positions in a bundle to the source it was made from.
// A nil *sourceMap maps nothing.
type sourceMap struct {
	sources  []string
	segments [][]segment // by bundle line, 0-based, each in column order
}

// segment says that a bundle line, from col on, came from a source
// position. Lines and columns are 0-based.
type segment struct {
	col                  int
	source, line, column int
}

// parseSourceMap reads a version 3 source map.
func parseSourceMap(data []byte) (*sourceMap, error) {
	var raw struct {
		Sources  []string `json:"sources"`
		Mappings string   `json:"mappings"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	m := &sourceMap{}
	for _, s := range raw.Sources {
		// esbuild names a source from the build's fs.FS "particle-fs:<path>".
		if _, p, ok := strings.Cut(s, ":"); ok {
			s = p
		}
		m.sources = append(m.sources, s)
	}
	// Every field but the bundle column runs on from the last one given,
	// across lines.
	var source, line, column int
	for _, l := range strings.Split(raw.Mappings, ";") {
		var segs []segment
		col := 0
		for _, field := range strings.Split(l, ",") {
			if field == "" {
				continue
			}
			v, err := decodeVLQ(field)
			if err != nil {
				return nil, err
			}
			col += v[0]
			if len(v) < 4 { // no source: generated code
				continue
			}
			source, line, column = source+v[1], line+v[2], column+v[3]
			if source < 0 || source >= len(m.sources) {
				return nil, fmt.Errorf("mapping names source %d of %d", source, len(m.sources))
			}
			segs = append(segs, segment{col, source, line, column})
		}
		m.segments = append(m.segments, segs)
	}
	return m, nil
}

// decodeVLQ decodes the base64 variable-length numbers of one mapping.
func decodeVLQ(s string) ([]int, error) {
	const digits = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	var out []int
	value, shift := 0, 0
	for _, c := range []byte(s) {
		d := strings.IndexByte(digits, c)
		if d < 0 || shift > 30 {
			return nil, errors.New("bad mapping " + strconv.Quote(s))
		}
		value |= (d & 31) << shift
		if d&32 != 0 {
			shift += 5
			continue
		}
		if value&1 != 0 {
			out = append(out, -(value >> 1))
		} else {
			out = append(out, value>>1)
		}
		value, shift = 0, 0
	}
	if shift != 0 || len(out) == 0 {
		return nil, errors.New("bad mapping " + strconv.Quote(s))
	}
	return out, nil
}

// position maps a bundle position, 1-based as in a stack trace, to one
// in the source, 1-based too.
func (m *sourceMap) position(line, col int) (file string, srcLine, srcCol int, ok bool) {
	if m == nil || line < 1 || line > len(m.segments) {
		return "", 0, 0, false
	}
	segs := m.segments[line-1]
	i := sort.Search(len(segs), func(i int) bool { return segs[i].col > col-1 }) - 1
	if i < 0 {
		return "", 0, 0, false
	}
	return m.sources[segs[i].source], segs[i].line + 1, segs[i].column + 1, true
}

// bundlePosition matches a position in a bundle, as the JS runtime
// writes it in a stack trace.
var bundlePosition = regexp.MustCompile(`(?:file://)?/particle/bundle\.mjs:(\d+):(\d+)`)

// runtimeFrame matches a stack trace's line for the JS runtime's own
// code, which means nothing to a particle's author.
var runtimeFrame = regexp.MustCompile(`(?m)\n\s+at [^\n]*\(bundle/script_module:\d+:\d+\)$`)

// rewrite makes the stack traces in text ones of the source: it replaces
// bundle positions with source positions, and drops the runtime's frames.
func (m *sourceMap) rewrite(text string) string {
	text = runtimeFrame.ReplaceAllString(text, "")
	return bundlePosition.ReplaceAllStringFunc(text, func(s string) string {
		if pos, _, ok := m.lookup(s); ok {
			return pos
		}
		return s
	})
}

// lookup maps the first bundle position in s.
func (m *sourceMap) lookup(s string) (pos, file string, ok bool) {
	match := bundlePosition.FindStringSubmatch(s)
	if match == nil {
		return "", "", false
	}
	l, _ := strconv.Atoi(match[1])
	c, _ := strconv.Atoi(match[2])
	file, line, col, ok := m.position(l, c)
	return fmt.Sprintf("%s:%d:%d", file, line, col), file, ok
}

// libraryFile is library.ts's path in a test file's bundle.
const libraryFile = "__particle_test__/lib.ts"

// stack returns the source positions in a stack trace from a test file,
// innermost first, without the test library's own.
func (m *sourceMap) stack(trace string) []string {
	var out []string
	for line := range strings.Lines(trace) {
		if pos, file, ok := m.lookup(line); ok && file != libraryFile {
			out = append(out, pos)
		}
	}
	return out
}

// particleSourceMap is the source map in a built JS particle, or nil for
// one without.
func particleSourceMap(particle fs.FS) *sourceMap {
	data, err := fs.ReadFile(particle, "bundle.mjs.map")
	if err != nil {
		return nil
	}
	m, err := parseSourceMap(data)
	if err != nil {
		return nil
	}
	return m
}

// pythonFrame matches a frame of a Python traceback in the source.
var pythonFrame = regexp.MustCompile(`(?m)^  File "` + sourceMount + `/(.+)", line (\d+)`)

// pythonStack returns the source positions in a Python traceback,
// innermost first.
func pythonStack(trace string) []string {
	var out []string
	for _, m := range pythonFrame.FindAllStringSubmatch(trace, -1) {
		out = append(out, m[1]+":"+m[2])
	}
	slices.Reverse(out)
	return out
}
