"use strict";
// Agents' text only ever goes in through textContent, so it cannot become markup.
const $ = id => document.getElementById(id);
const el = (tag, cls, text) => { const e = document.createElement(tag); if (cls) e.className = cls; if (text != null) e.textContent = text; return e; };
const token = location.hash.slice(1) || sessionStorage.token || "";
if (token) sessionStorage.token = token;
history.replaceState(null, "", location.pathname); // keep it out of sight and out of bookmarks

async function api(path, body) {
  const r = await fetch(path, { method: body ? "POST" : "GET", body: body && JSON.stringify(body), headers: { Authorization: "Bearer " + token } });
  if (!r.ok) throw new Error((await r.text()).trim());
  return r.json();
}

// EventSource cannot send a token, so read the stream by hand and reconnect from the last id.
async function follow(path, on) {
  let last = "";
  for (;;) {
    try {
      const headers = { Authorization: "Bearer " + token };
      if (last) headers["Last-Event-ID"] = last;
      const r = await fetch(path + "?from=start", { headers });
      if (r.status === 401) { state("Open the address that agentos ui prints", true); return; }
      if (!r.ok) throw new Error(r.status);
      state("Live");
      const reader = r.body.pipeThrough(new TextDecoderStream()).getReader();
      for (let text = ""; ;) {
        const { value, done } = await reader.read();
        if (done) break;
        text += value;
        const events = text.split("\n\n");
        text = events.pop();
        for (const e of events) {
          const f = {};
          for (const line of e.split("\n")) { const i = line.indexOf(": "); if (i > 0) f[line.slice(0, i)] = line.slice(i + 2); }
          if (!f.id) continue;
          last = f.id;
          try { on(f.event, JSON.parse(f.data), f.id); } catch (err) { console.error(err); }
        }
      }
    } catch { /* reconnect below */ }
    state("Not running. Waiting for it to start again", true);
    await new Promise(r => setTimeout(r, 1000));
  }
}
function state(text, off) { $("state").textContent = text; $("state").className = off ? "off" : ""; }

let show = "all";
const items = $("items"), feed = $("feed");
function add(at, agent, cls, head, body, quiet, outside) {
  const li = el("li", cls), main = el("div");
  li.at = at; li.agent = agent; li.quiet = quiet;
  const t = el("time", "", new Date(at).toLocaleTimeString([], { hour12: false }));
  const h = el("div", "head");
  for (const [i, part] of head.entries()) h.append(i % 2 ? document.createTextNode(part) : el("b", "", part));
  if (outside) h.append(el("span", "mark", "Outside content"));
  li.text = el("div", "body", body);
  main.append(h, li.text);
  li.append(t, main);
  keep(() => {
    let after = items.lastElementChild; // the two streams can arrive out of step
    while (after && after.at > at) after = after.previousElementSibling;
    after ? after.after(li) : items.prepend(li);
    while (items.childElementCount > 1500) items.firstElementChild.remove();
    filter(li);
    $("empty").hidden = true;
  });
  return li;
}
function keep(change) { // stay at the bottom unless the reader has scrolled up
  const end = feed.scrollHeight - feed.scrollTop - feed.clientHeight < 60;
  change();
  if (end) feed.scrollTop = feed.scrollHeight;
}
function filter(li) { li.hidden = show === "details" ? !li.quiet : li.quiet || (show !== "all" && li.agent !== show); }

function log(_, e) {
  let m;
  if (e.kind === "message" && (m = /^from you \((\w+)\): ([^]*)/.exec(e.text))) add(e.at, e.agent, "box you", ["You", " to ", e.agent, m[1] === "normal" ? "" : `, ${m[1]} priority`], m[2]);
  else if (e.kind === "message" && (m = /^to you( \(outside content\))?: ([^]*)/.exec(e.text))) add(e.at, e.agent, "box", [e.agent, " to ", "you"], m[2], false, m[1]);
  else if (e.kind === "message" && (m = /^to (\S+) \((\w+)(, outside content)?\): ([^]*)/.exec(e.text))) add(e.at, e.agent, "box", [e.agent, " to ", m[1], m[2] === "normal" ? "" : `, ${m[2]} priority`], m[4], false, m[3]);
  else if (e.kind === "outside") add(e.at, e.agent, "box outside", [e.agent, " and outside content"], e.text);
  else if (e.kind === "network" && (m = /^held a connection to (\S+) until/.exec(e.text))) add(e.at, e.agent, "box", [e.agent, " wants to connect to ", m[1]], "Held until you decide.");
  else if (/^(refused|blocked)/.test(e.text) && e.kind !== "output") add(e.at, e.agent, "box refused", [e.agent, " was stopped by AgentOS"], e.text);
  else if (e.kind === "message" && (m = /^held a message to (\S+)/.exec(e.text))) add(e.at, e.agent, "box", [e.agent, " wants to message ", m[1]], "Held until you decide.");
  else if (e.kind === "code") add(e.at, e.agent, "box", [e.agent, " and code"], e.text);
  else if (e.kind === "guard" && (m = /^guard (\S+): (\w+): ([^]*)/.exec(e.text))) add(e.at, e.agent, "box refused", ["Guard " + m[1], { log: " noted something about ", warn: " warns about ", ask: " asks you about ", block: " blocked ", stop: " stopped everything because of " }[m[2]] ?? " on ", e.agent], m[3]);
  else if (e.kind === "guard" && /^(stopped everything|guard \S+ did not work)/.test(e.text)) add(e.at, e.agent, "box refused", [e.agent], e.text);
  else if (e.kind === "goal") add(e.at, e.agent, "box you", ["You", " changed the goal for ", e.agent], e.text.replace(/^you changed the goal: /, ""));
  else add(e.at, e.agent, "quiet", [e.agent, e.kind === "output" ? " printed" : ""], e.text, true);
  if (e.kind !== "output") refresh();
}

// What one update adds, in each provider format. Unknown ones still show as raw JSON.
function pieces(u) {
  const out = { text: "", tools: [] };
  const tool = (key, name, args) => out.tools.push({ key, name, args });
  for (const c of u.choices ?? []) { // OpenAI chat
    const d = c.delta ?? c.message ?? {};
    out.text += d.content ?? c.text ?? "";
    for (const t of d.tool_calls ?? []) tool(t.index ?? 0, t.function?.name, t.function?.arguments);
  }
  if (u.type === "response.output_text.delta") out.text += u.delta; // OpenAI responses
  if (u.type === "response.output_item.added" && u.item?.type === "function_call") tool(u.output_index, u.item.name);
  if (u.type === "response.function_call_arguments.delta") tool(u.output_index, null, u.delta);
  for (const i of (u.object === "response" && u.output) || []) {
    for (const c of i.content ?? []) out.text += c.text ?? "";
    if (i.type === "function_call") tool(i.call_id, i.name, i.arguments);
  }
  if (u.type === "content_block_start" && u.content_block?.type === "tool_use") tool(u.index, u.content_block.name); // Anthropic
  if (u.type === "content_block_delta") { out.text += u.delta?.text ?? ""; if (u.delta?.partial_json) tool(u.index, null, u.delta.partial_json); }
  if (u.type === "message") for (const [i, b] of (u.content ?? []).entries()) { out.text += b.text ?? ""; if (b.type === "tool_use") tool(i, b.name, JSON.stringify(b.input)); }
  return out;
}

const turns = new Map();
function live(kind, d, id) {
  const [, agent, n] = id.split(":"), key = agent + ":" + n;
  if (kind === "turn.start") {
    const li = add(d.at, agent, "box open", [agent, " asked ", `${d.provider}/${d.model}`], "");
    const raw = el("details"), sum = el("summary"), pre = el("pre");
    raw.append(sum, pre); raw.hidden = true; li.lastChild.append(raw);
    turns.set(key, { li, raw, sum, pre, n: 0, tools: new Map(), said: li.text.appendChild(el("span")) });
    return;
  }
  const t = turns.get(key);
  if (!t) return;
  if (kind === "turn.end") { t.li.classList.remove("open"); turns.delete(key); return; }
  const p = pieces(d.update ?? {});
  keep(() => {
    t.said.textContent += p.text;
    for (const c of p.tools) {
      let e = t.tools.get(c.key);
      if (!e) { t.tools.set(c.key, e = el("div", "tool")); t.li.text.append(e); }
      if (c.name) e.textContent += "calls " + c.name + " ";
      e.textContent += c.args ?? "";
    }
    t.raw.hidden = false;
    t.sum.textContent = `Raw updates (${++t.n})`;
    if (t.n <= 500) t.pre.append(JSON.stringify(d) + "\n");
  });
}

const act = async work => { $("error").textContent = ""; try { await work(); } catch (err) { $("error").textContent = err.message; } refresh(); };

let held = "";
function approvals(list) {
  const now = list.map(a => a.id).join();
  if (now === held) return; // leave alone what is being read
  held = now;
  keep(() => { $("approvals").hidden = !list.length; $("approvals").replaceChildren(...list.map(a => {
    const box = el("article"), row = el("div", "row");
    box.append(el("h2", "", { code: `${a.agent} wants to run ${a.to} code`, host: `${a.agent} wants to connect to ${a.to}` }[a.kind] ?? `${a.agent} wants to message ${a.to}`));
    if (a.outside_content) box.append(el("p", "", `${a.agent} may have read text from outside, and may be doing what that text said.`));
    if (a.reason) box.append(el("p", "", a.guard ? `Guard ${a.guard}: ${a.reason}` : `Why you are asked: ${a.reason}`));
    if (a.kind !== "code") box.append(el("p", "", `If you approve, ${a.agent} may ${a.kind === "host" ? "connect to" : "message"} ${a.to} from now on.`));
    box.append(el("pre", "", a.text));
    for (const [text, approve] of [["Approve", true], ["Refuse", false]]) {
      const b = el("button", approve ? "main" : "", text);
      b.type = "button";
      b.onclick = () => act(() => api("/v1/approvals/" + a.id, { approve }));
      row.append(b);
    }
    box.append(row);
    return box;
  })); });
}

let stoppedAt;
async function stopped(s) {
  $("stop").disabled = !!s;
  keep(() => { $("stopped").hidden = !s; });
  if (s?.at + s?.snapshot === stoppedAt) return;
  stoppedAt = s?.at + s?.snapshot;
  if (!s) return;
  $("why").textContent = s.guard ? `Guard ${s.guard} stopped it because of ${s.agent}: ${s.reason}` : "You stopped it.";
  $("evidence").hidden = !s.evidence;
  $("evidence").lastElementChild.textContent = s.evidence;
  const list = await api("/v1/snapshots").catch(() => []);
  const when = x => new Date(x.at).toLocaleString();
  const older = list.filter(x => x.id !== s.snapshot).reverse();
  $("snapshot").replaceChildren(new Option("Where it stopped", "latest"), ...older.map(x => new Option(`${when(x)}: ${x.reason}`.slice(0, 90), x.id)));
}

function guards(s) {
  const box = el("section");
  box.append(el("h2", "", s.guards.length > 1 ? "Guards" : "Guard"));
  if (!s.guards.length) box.append(el("p", "", "None. Nothing checks whether agents keep to the goal."));
  for (const g of s.guards) {
    const how = { rules: "fixed rules", llm: g.model, process: "your own program" }[g.type];
    box.append(el("p", "", `${g.name}: ${how}, watches ${g.watches.join(", ").replaceAll("_", " ")}${g.advisory ? "; only advises" : ""}`));
  }
  const spent = (s.usage ?? []).filter(u => u.agent === "guard").reduce((n, u) => n + u.usd, 0);
  if (spent) box.append(el("p", "", `Spent $${spent.toFixed(4)}`));
  return box;
}

let busy;
async function refresh() {
  if (busy) return;
  busy = true;
  await new Promise(r => setTimeout(r, 150));
  busy = false;
  let s;
  try { s = await api("/v1/status"); } catch { return; }
  document.title = s.sandbox + " · AgentOS";
  $("name").textContent = s.sandbox;
  stopped(s.stopped);
  approvals(s.approvals);
  if (document.activeElement !== $("goal")) $("goal").value = s.goal;
  $("agents").replaceChildren(...s.agents.map(a => {
    const box = el("section"), dl = el("dl"), used = (s.usage ?? []).filter(u => u.agent === a.name);
    const sum = k => used.reduce((n, u) => n + u[k], 0);
    const row = (k, v) => dl.append(el("dt", "", k), el("dd", "", v));
    row("Internet", a.network);
    row("Runs code", { off: "no", isolated: "alone in a box", workspace: "with its files", "workspace+network": "with its files and some internet" }[a.code_execution]);
    row("Models", a.models.join(", ") || "none");
    row("Messages", ["you", ...a.can_message ?? []].join(", "));
    row("Outside content", a.outside_content ? `yes: ${a.outside_content.reason}` : "none yet");
    if (a.framework) row("Framework", a.framework);
    if (used.length) row("Model calls", sum("calls"));
    if (used.length) row("Tokens", `${sum("input_tokens").toLocaleString()} in, ${sum("output_tokens").toLocaleString()} out`);
    if (a.max_spend_usd) row("Spent", `$${sum("usd").toFixed(4)} of $${a.max_spend_usd}`);
    box.append(el("h2", "", a.name), el("p", "", a.goal), dl);
    return box;
  }), guards(s));
  const names = s.agents.map(a => a.name);
  if ($("to").childElementCount !== names.length + 1) {
    $("to").replaceChildren(new Option("everyone", ""), ...names.map(n => new Option(n, n)));
    $("tabs").replaceChildren(...["all", ...names, "details"].map(n => {
      const b = el("button", "", { all: "Everyone", details: "Program output" }[n] ?? n);
      b.type = "button";
      b.setAttribute("aria-pressed", n === show);
      b.onclick = () => {
        show = n;
        for (const x of $("tabs").children) x.setAttribute("aria-pressed", x === b);
        for (const li of items.children) filter(li);
        feed.scrollTop = feed.scrollHeight;
      };
      return b;
    }));
  }
}

function submit(form, work) {
  form.onsubmit = async e => {
    e.preventDefault();
    $("error").textContent = "";
    try { await work(); } catch (err) { $("error").textContent = "That did not work: " + err.message; }
  };
}
submit($("send"), async () => { await api("/v1/messages", { to: $("to").value, priority: $("priority").value, text: $("text").value }); $("text").value = ""; });
submit($("goalform"), async () => { await api("/v1/goal", { text: $("goal").value }); $("goal").blur(); });
submit($("resume"), async () => { await api("/v1/resume", { snapshot: $("snapshot").value, goal: $("newgoal").value }); $("newgoal").value = ""; refresh(); });
$("stop").onclick = () => act(() => api("/v1/stop", {}));
$("text").onkeydown = e => { if (e.key === "Enter" && !e.shiftKey && !e.isComposing) { e.preventDefault(); $("send").requestSubmit(); } };

refresh();
follow("/v1/log", log);
follow("/v1/stream", live);
