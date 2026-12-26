package localapi

import (
	"encoding/json"
	"fmt"
	"strings"
)

type unavailableToolError struct {
	name string
}

func (e *unavailableToolError) Error() string {
	return fmt.Sprintf("model called unavailable tool %q", e.name)
}

type toolRetryError struct {
	cause error
}

func (e *toolRetryError) Error() string {
	return "tool selection retry failed: " + e.cause.Error()
}

func (e *toolRetryError) Unwrap() error { return e.cause }

// A full opener can begin a call suffix, and a partial opener can span chunks.
// The final parser handles examples and Markdown fences in the buffered suffix.
func toolTextPrefix(text string) (safe string, hold bool) {
	if start := strings.Index(text, openCall); start >= 0 {
		return text[:start], true
	}
	for size := min(len(text), len(openCall)-1); size > 0; size-- {
		if strings.HasSuffix(text, openCall[:size]) {
			return text[:len(text)-size], false
		}
	}
	return text, false
}

// A call begins on its own line outside Markdown code fences. Inline tags,
// quoted lines, and indented code are ordinary assistant text.
func callSuffixStart(answer string) int {
	offset := 0
	var fence byte
	var width int
	for line := range strings.SplitSeq(answer, "\n") {
		text := strings.TrimLeft(line, " ")
		indent := len(line) - len(text)
		if indent < 4 && len(text) > 0 {
			mark := text[0]
			if mark == '`' || mark == '~' {
				n := 0
				for n < len(text) && text[n] == mark {
					n++
				}
				if fence == 0 && n >= 3 && (mark != '`' || !strings.Contains(text[n:], "`")) {
					fence, width = mark, n
				} else if fence == mark && n >= width && strings.TrimSpace(text[n:]) == "" {
					fence, width = 0, 0
				}
			}
			if fence == 0 && strings.HasPrefix(text, openCall) {
				return offset + indent
			}
		}
		offset += len(line) + 1
	}
	return -1
}

// Qwen's checkpoint template uses function and parameter tags inside the
// tool_call envelope. Keep string parameters as text and decode typed JSON
// parameters according to the client schema before validating the whole call.
func (p *chatPlan) parseQwenCall(text string) (invocation, string, error) {
	name, rest, ok := strings.Cut(strings.TrimPrefix(text, "<function="), ">")
	if !ok || !functionName.MatchString(name) {
		return invocation{}, "", errInvalidOutput
	}
	schema := p.allowed[name]
	args := make(map[string]json.RawMessage)
	rest = strings.TrimSpace(rest)
	for strings.HasPrefix(rest, "<parameter=") {
		key, parameter, found := strings.Cut(strings.TrimPrefix(rest, "<parameter="), ">")
		value, remaining, closed := strings.Cut(parameter, "</parameter>")
		if !found || !closed || key == "" || strings.ContainsAny(key, "<>\r\n") || args[key] != nil {
			return invocation{}, "", errInvalidOutput
		}
		value = strings.TrimPrefix(strings.TrimPrefix(value, "\r"), "\n")
		value = strings.TrimSuffix(strings.TrimSuffix(value, "\n"), "\r")
		raw, _ := json.Marshal(value)
		if schema != nil {
			property := schema.Properties[key]
			if property != nil && !validJSON(string(raw), false, property) && validJSON(strings.TrimSpace(value), false, property) {
				raw = []byte(strings.TrimSpace(value))
			}
		}
		args[key] = raw
		rest = strings.TrimSpace(remaining)
	}
	rest, ok = strings.CutPrefix(rest, "</function>")
	if !ok {
		return invocation{}, "", errInvalidOutput
	}
	raw, err := json.Marshal(args)
	return invocation{Name: name, Arguments: raw}, rest, err
}
