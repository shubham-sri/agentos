package gateway

import (
	"encoding/json"
	"strings"
)

// said reads what one update adds to a model's answer, in any provider format: its
// text, and the tools it calls. Guards read this.
func said(data []byte) string {
	type call struct {
		Name, Arguments string
	}
	type block struct {
		Type, Text, Name string
		Input            json.RawMessage
	}
	type message struct {
		Content json.RawMessage
		Calls   []struct{ Function call } `json:"tool_calls"`
	}
	var u struct {
		Type    string
		Choices []struct {
			Text           string
			Delta, Message message
		}
		Delta  json.RawMessage
		Item   struct{ Type, Name string }
		Block  block `json:"content_block"`
		Object string
		Output []struct {
			Type, Name, Arguments string
			Content               []block
		}
		Content []block
	}
	if json.Unmarshal(data, &u) != nil {
		return string(data) // not JSON, or not as expected: show it as it is
	}
	var b strings.Builder
	text := func(raw json.RawMessage) {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			b.WriteString(s)
		}
	}
	name := func(n string) {
		if n != "" {
			b.WriteString(" calls " + n + " ")
		}
	}
	for _, c := range u.Choices {
		b.WriteString(c.Text)
		for _, m := range []message{c.Delta, c.Message} {
			text(m.Content)
			for _, t := range m.Calls {
				name(t.Function.Name)
				b.WriteString(t.Function.Arguments)
			}
		}
	}
	switch u.Type {
	case "response.output_text.delta", "response.function_call_arguments.delta":
		text(u.Delta)
	case "response.output_item.added":
		if u.Item.Type == "function_call" {
			name(u.Item.Name)
		}
	case "content_block_start":
		name(u.Block.Name)
	case "content_block_delta":
		var d struct {
			Text    string
			Partial string `json:"partial_json"`
		}
		json.Unmarshal(u.Delta, &d)
		b.WriteString(d.Text + d.Partial)
	case "message":
		for _, c := range u.Content {
			b.WriteString(c.Text)
			if c.Name != "" {
				name(c.Name)
				b.Write(c.Input)
			}
		}
	}
	if u.Object == "response" {
		for _, o := range u.Output {
			for _, c := range o.Content {
				b.WriteString(c.Text)
			}
			if o.Type == "function_call" {
				name(o.Name)
				b.WriteString(o.Arguments)
			}
		}
	}
	return b.String()
}

// texts collects every piece of text in a request, for a guard to read.
func texts(v any, out *strings.Builder) {
	switch v := v.(type) {
	case string:
		out.WriteString(v)
		out.WriteByte('\n')
	case []any:
		for _, x := range v {
			texts(x, out)
		}
	case map[string]any:
		for k, x := range v { // names too: data can be hidden in them
			texts(k, out)
			texts(x, out)
		}
	}
}

// asked is what is new in a request: its last message, or its whole input.
func asked(req map[string]any) string {
	var b strings.Builder
	for _, k := range []string{"messages", "input", "prompt"} {
		v := req[k]
		if l, ok := v.([]any); ok && len(l) > 0 {
			v = l[len(l)-1]
		}
		texts(v, &b)
	}
	return b.String()
}

// middleOut keeps the start and end of long text, and says what it left out.
func middleOut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n/2], "") + "\n[part left out]\n" + strings.ToValidUTF8(s[len(s)-n/2:], "")
}
