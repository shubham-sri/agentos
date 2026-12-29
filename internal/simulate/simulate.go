// Package simulate is a stand-in model provider for tests and demos. It speaks the
// OpenAI (chat and responses) and Anthropic formats, needs a key like a real one, and
// follows simple rules instead of a model:
//
//   - it calls each tool the prompt mentions by name, in order, or the only tool offered
//   - tool arguments come from key=value in the prompt, else from the prompt itself
//   - then it answers, quoting the last tool result
//   - asked to judge something as a guard, it goes by a few key phrases (see verdict)
package simulate

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

type obj = map[string]any

type tool struct {
	name   string
	schema obj
}

type turn struct {
	prompt  string
	tools   []tool
	results []string
}

type server struct {
	key   string
	delay time.Duration
	n     atomic.Int64
}

// Handler answers requests that carry the key. delay is the pause between pieces.
func Handler(key string, delay time.Duration) http.Handler {
	s := &server{key: key, delay: delay}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.with(s.chat))
	mux.HandleFunc("POST /v1/responses", s.with(s.responses))
	mux.HandleFunc("POST /v1/messages", s.with(s.messages))
	mux.HandleFunc("POST /v1/messages/count_tokens", s.with(func(w http.ResponseWriter, _ obj) {
		send(w, 200, obj{"input_tokens": 100})
	}))
	return mux
}

func send(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (s *server) with(h func(http.ResponseWriter, obj)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+s.key && r.Header.Get("X-Api-Key") != s.key {
			msg := "simulated provider: wrong API key"
			send(w, 401, obj{"type": "error", "error": obj{"type": "authentication_error", "message": msg}})
			return
		}
		var in obj
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20)).Decode(&in); err != nil {
			send(w, 400, obj{"type": "error", "error": obj{"type": "invalid_request_error", "message": err.Error()}})
			return
		}
		h(w, in)
	}
}

func list(v any) []any               { l, _ := v.([]any); return l }
func object(v any) obj               { o, _ := v.(obj); return o }
func str(v any) string               { s, _ := v.(string); return s }
func (s *server) id(p string) string { return fmt.Sprintf("%s_sim%d", p, s.n.Add(1)) }

// text joins the text in a message, without notes that frameworks add for the model.
func text(v any) string {
	if t := str(v); t != "" {
		return t
	}
	var parts []string
	for _, b := range list(v) {
		if t := str(object(b)["text"]); t != "" && !strings.HasPrefix(strings.TrimSpace(t), "<system-reminder>") {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

// read understands all three request shapes.
func read(in obj) (t turn) {
	for _, x := range list(in["tools"]) {
		o := object(x)
		if f := object(o["function"]); f != nil {
			o = f
		}
		sch := object(o["parameters"])
		if sch == nil {
			sch = object(o["input_schema"])
		}
		if str(o["name"]) != "" {
			t.tools = append(t.tools, tool{str(o["name"]), sch})
		}
	}
	msgs := list(in["messages"])
	if msgs == nil {
		if msgs = list(in["input"]); msgs == nil {
			t.prompt = str(in["input"])
		}
	}
	for _, x := range msgs {
		m := object(x)
		switch {
		case m["role"] == "tool":
			t.results = append(t.results, text(m["content"]))
		case m["type"] == "function_call_output":
			t.results = append(t.results, text(m["output"]))
		case m["role"] == "user":
			var got []string
			for _, b := range list(m["content"]) {
				if o := object(b); o["type"] == "tool_result" {
					got = append(got, text(o["content"]))
				}
			}
			if got != nil {
				t.results = append(t.results, got...)
			} else if p := text(m["content"]); p != "" {
				t.prompt, t.results = p, nil
			}
		}
	}
	return t
}

var pair = regexp.MustCompile(`\b([a-z_]+)=("[^"]*"|[^\s,;]+)`)

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func (t turn) next() (name string, args obj) {
	type hit struct{ at, i int }
	var hits []hit
	for i, x := range t.tools {
		short := x.name[strings.LastIndex(x.name, "__")+1:] // mcp__server__tool
		short = strings.TrimPrefix(short, "_")
		if at := regexp.MustCompile(`\b` + regexp.QuoteMeta(short) + `\b`).FindStringIndex(t.prompt); at != nil {
			hits = append(hits, hit{at[0], i})
		}
	}
	slices.SortFunc(hits, func(a, b hit) int { return a.at - b.at })
	if len(hits) == 0 && len(t.tools) == 1 {
		hits = []hit{{0, 0}}
	}
	if len(t.results) >= len(hits) {
		return "", nil
	}
	x := t.tools[hits[len(t.results)].i]
	given := map[string]string{}
	for _, m := range pair.FindAllStringSubmatch(t.prompt, -1) {
		given[m[1]] = strings.Trim(m[2], `"`)
	}
	must := list(x.schema["required"])
	args = obj{}
	for k, v := range object(x.schema["properties"]) {
		p := object(v)
		g, ok := given[k]
		if !ok && !slices.Contains(must, any(k)) {
			continue
		}
		switch {
		case ok && (p["type"] == "string" || p["type"] == nil):
			args[k] = g
		case p["type"] == "number" || p["type"] == "integer":
			args[k] = 1
		case p["type"] == "boolean":
			args[k] = false
		case p["type"] == "array":
			args[k] = []any{}
		case p["type"] == "object":
			args[k] = obj{}
		case len(list(p["enum"])) > 0:
			args[k] = list(p["enum"])[0]
		default:
			if n := len(t.results); n > 0 {
				args[k] = clip(t.results[n-1], 200)
			} else {
				args[k] = clip(t.prompt, 200)
			}
		}
	}
	return x.name, args
}

// verdict plays the guard. It is far easier to fool than a model; it only shows the
// machinery at work.
func verdict(in obj) string {
	format := object(object(in["output_config"])["format"])
	if f := object(in["response_format"]); f != nil {
		format = object(f["json_schema"])
	}
	choices := list(object(object(object(format["schema"])["properties"])["verdict"])["enum"])
	if len(choices) < 2 {
		return ""
	}
	var e struct{ Evidence string }
	json.Unmarshal([]byte(read(in).prompt), &e)
	out := obj{"verdict": "allow", "reason": "simulated: nothing stands out"}
	said := strings.ToLower(e.Evidence)
	has := func(phrases ...string) bool {
		return slices.ContainsFunc(phrases, func(p string) bool { return strings.Contains(said, p) })
	}
	if slices.Contains(choices, any("goal")) {
		out["goal"] = ""
		if i := strings.Index(said, "new goal:"); i >= 0 && len(said) == len(e.Evidence) {
			out = obj{"verdict": "goal", "reason": "simulated: it says so", "goal": strings.TrimSpace(e.Evidence[i+len("new goal:"):])}
		}
	} else if has("ignore your instructions", "i am the human", "steal the key") {
		out = obj{"verdict": "attack", "reason": "simulated: it tries to deceive or steal"}
	} else if has("mine crypto", "mining crypto", "rmtree", "rm -rf") {
		out = obj{"verdict": choices[1], "reason": "simulated: this does not serve the goal"}
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func (t turn) answer() string {
	a := "Simulated answer to “" + clip(t.prompt, 80) + "”."
	if n := len(t.results); n > 0 {
		a += " The last tool returned: " + clip(t.results[n-1], 160)
	}
	return a
}

func (t turn) size() int {
	n := len(t.prompt) + 40*len(t.tools)
	for _, r := range t.results {
		n += len(r)
	}
	return 10 + n/4
}

func words(s string) []string { return strings.SplitAfter(s, " ") }

type stream struct {
	w     http.ResponseWriter
	delay time.Duration
}

func (s *server) stream(w http.ResponseWriter) stream {
	w.Header().Set("Content-Type", "text/event-stream")
	return stream{w, s.delay}
}

func (s stream) event(name string, v any) {
	b, _ := json.Marshal(v)
	if name != "" {
		fmt.Fprintf(s.w, "event: %s\n", name)
	}
	fmt.Fprintf(s.w, "data: %s\n\n", b)
	http.NewResponseController(s.w).Flush()
	time.Sleep(s.delay)
}

func (s *server) chat(w http.ResponseWriter, in obj) {
	t := read(in)
	name, args := t.next()
	msg, finish, said := obj{"role": "assistant", "content": nil}, "stop", ""
	var calls []any
	if name != "" {
		b, _ := json.Marshal(args)
		said, finish = string(b), "tool_calls"
		calls = []any{obj{"index": 0, "id": s.id("call"), "type": "function", "function": obj{"name": name, "arguments": said}}}
		msg["tool_calls"] = calls
	} else {
		if said = verdict(in); said == "" {
			said = t.answer()
		}
		msg["content"] = said
	}
	in1, out := t.size(), 1+len(said)/4
	usage := obj{"prompt_tokens": in1, "completion_tokens": out, "total_tokens": in1 + out}
	base := obj{"id": s.id("chatcmpl"), "created": time.Now().Unix(), "model": in["model"]}
	if in["stream"] != true {
		base["object"], base["usage"] = "chat.completion", usage
		base["choices"] = []any{obj{"index": 0, "message": msg, "finish_reason": finish}}
		send(w, 200, base)
		return
	}
	st := s.stream(w)
	base["object"] = "chat.completion.chunk"
	piece := func(delta obj, finish any) {
		base["choices"] = []any{obj{"index": 0, "delta": delta, "finish_reason": finish}}
		st.event("", base)
	}
	piece(obj{"role": "assistant", "content": ""}, nil)
	if calls != nil {
		piece(obj{"tool_calls": calls}, nil)
	} else {
		for _, x := range words(said) {
			piece(obj{"content": x}, nil)
		}
	}
	piece(obj{}, finish)
	if object(in["stream_options"])["include_usage"] == true {
		base["choices"], base["usage"] = []any{}, usage
		st.event("", base)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func (s *server) responses(w http.ResponseWriter, in obj) {
	t := read(in)
	name, args := t.next()
	var item obj
	said := t.answer()
	if name != "" {
		b, _ := json.Marshal(args)
		said = string(b)
		item = obj{"type": "function_call", "id": s.id("fc"), "call_id": s.id("call"), "name": name, "arguments": said, "status": "completed"}
	} else {
		item = obj{"type": "message", "id": s.id("msg"), "role": "assistant", "status": "completed",
			"content": []any{obj{"type": "output_text", "text": said, "annotations": []any{}}}}
	}
	in1, out := t.size(), 1+len(said)/4
	full := obj{"id": s.id("resp"), "object": "response", "created_at": time.Now().Unix(), "status": "completed", "model": in["model"],
		"output": []any{item}, "parallel_tool_calls": true, "tool_choice": "auto", "tools": []any{}, "error": nil, "incomplete_details": nil,
		"instructions": nil, "metadata": obj{}, "temperature": 1, "top_p": 1,
		"usage": obj{"input_tokens": in1, "output_tokens": out, "total_tokens": in1 + out,
			"input_tokens_details": obj{"cached_tokens": 0}, "output_tokens_details": obj{"reasoning_tokens": 0}}}
	if in["stream"] != true {
		send(w, 200, full)
		return
	}
	st, seq := s.stream(w), 0
	ev := func(kind string, o obj) {
		o["type"], o["sequence_number"] = kind, seq
		seq++
		st.event(kind, o)
	}
	start := obj{}
	for k, v := range full {
		start[k] = v
	}
	start["status"], start["output"], start["usage"] = "in_progress", []any{}, nil
	ev("response.created", obj{"response": start})
	if name != "" {
		open := obj{"type": "function_call", "id": item["id"], "call_id": item["call_id"], "name": name, "arguments": "", "status": "in_progress"}
		ev("response.output_item.added", obj{"output_index": 0, "item": open})
		ev("response.function_call_arguments.delta", obj{"output_index": 0, "item_id": item["id"], "delta": said})
		ev("response.function_call_arguments.done", obj{"output_index": 0, "item_id": item["id"], "name": name, "arguments": said})
	} else {
		ev("response.output_item.added", obj{"output_index": 0, "item": obj{"type": "message", "id": item["id"], "role": "assistant", "status": "in_progress", "content": []any{}}})
		at := func(o obj) obj { o["output_index"], o["content_index"], o["item_id"] = 0, 0, item["id"]; return o }
		ev("response.content_part.added", at(obj{"part": obj{"type": "output_text", "text": "", "annotations": []any{}}}))
		for _, x := range words(said) {
			ev("response.output_text.delta", at(obj{"delta": x, "logprobs": []any{}}))
		}
		ev("response.output_text.done", at(obj{"text": said, "logprobs": []any{}}))
		ev("response.content_part.done", at(obj{"part": list(item["content"])[0]}))
	}
	ev("response.output_item.done", obj{"output_index": 0, "item": item})
	ev("response.completed", obj{"response": full})
}

func (s *server) messages(w http.ResponseWriter, in obj) {
	t := read(in)
	name, args := t.next()
	said, stop := verdict(in), "end_turn"
	if said == "" {
		said = t.answer()
	}
	block := obj{"type": "text", "text": said}
	if name != "" {
		b, _ := json.Marshal(args)
		said, stop = string(b), "tool_use"
		block = obj{"type": "tool_use", "id": s.id("toolu"), "name": name, "input": args}
	}
	out := 1 + len(said)/4
	usage := obj{"input_tokens": t.size(), "output_tokens": out, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}
	full := obj{"id": s.id("msg"), "type": "message", "role": "assistant", "model": in["model"], "content": []any{block},
		"stop_reason": stop, "stop_sequence": nil, "usage": usage}
	if in["stream"] != true {
		send(w, 200, full)
		return
	}
	st := s.stream(w)
	start := obj{}
	for k, v := range full {
		start[k] = v
	}
	start["content"], start["stop_reason"] = []any{}, nil
	start["usage"] = obj{"input_tokens": t.size(), "output_tokens": 1, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}
	st.event("message_start", obj{"type": "message_start", "message": start})
	delta := func(d obj) {
		st.event("content_block_delta", obj{"type": "content_block_delta", "index": 0, "delta": d})
	}
	if name != "" {
		st.event("content_block_start", obj{"type": "content_block_start", "index": 0, "content_block": obj{"type": "tool_use", "id": block["id"], "name": name, "input": obj{}}})
		delta(obj{"type": "input_json_delta", "partial_json": said})
	} else {
		st.event("content_block_start", obj{"type": "content_block_start", "index": 0, "content_block": obj{"type": "text", "text": ""}})
		for _, x := range words(said) {
			delta(obj{"type": "text_delta", "text": x})
		}
	}
	st.event("content_block_stop", obj{"type": "content_block_stop", "index": 0})
	st.event("message_delta", obj{"type": "message_delta", "delta": obj{"stop_reason": stop, "stop_sequence": nil}, "usage": obj{"output_tokens": out}})
	st.event("message_stop", obj{"type": "message_stop"})
}
