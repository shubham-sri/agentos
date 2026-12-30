package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func load(t *testing.T, text string) (*Sandbox, error) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("AGENTOS_HOME", filepath.Join(root, "state"))
	proj := filepath.Join(root, "proj")
	if err := os.MkdirAll(filepath.Join(proj, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "state"), filepath.Join(proj, "sneaky")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(proj, FileName)
	if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return Load(file)
}

const head = "[sandbox]\nname='s'\ngoal='g'\n[agents.a]\ncommand=['x']\n"

func TestDefaultsAreMinimal(t *testing.T) {
	sb, err := load(t, head)
	if err != nil {
		t.Fatal(err)
	}
	a := sb.Agents[0].Access
	if a.Network != "none" || a.CPUs != 0.5 || a.MemoryMB != 256 || len(a.Mounts) != 0 || len(a.EnvFromHost) != 0 {
		t.Fatalf("not minimal: %+v", a)
	}
	if a.Allows("example.com", 443) {
		t.Fatal("minimal must not reach the internet")
	}
}

func TestOverrides(t *testing.T) {
	sb, err := load(t, head+"access={profile='standard',cpus=2,memory_mb=99,allow_hosts=['API.example.com'],mounts=['./data:/data:ro']}\n")
	if err != nil {
		t.Fatal(err)
	}
	a := sb.Agents[0].Access
	if a.CPUs != 2 || a.MemoryMB != 99 || a.PIDs != 256 || len(a.Mounts) != 1 || a.Mounts[0].Writable {
		t.Fatalf("%+v", a)
	}
	if !a.Allows("api.EXAMPLE.com.", 443) {
		t.Fatal("host match should ignore case and a trailing dot")
	}
}

const kube = "[kubernetes]\ncontext='c'\nnamespace='n'\nregistry='r.example/x'\n"

func serve(listen string) string {
	return strings.Replace(head, "[agents.a]", "[agents.a]\ndescription='d'", 1) + "[serve]\nagents=['a']\n" + listen + "\n[serve.callers]\nc='TOKEN'\n"
}

func TestServeAndPeers(t *testing.T) {
	sb, err := load(t, strings.Replace(serve("listen='127.0.0.1:7443'"), "[serve]", "access={can_message=['p']}\n[[peers]]\nname='p'\nurl='https://x.example:7443/'\n[serve]", 1))
	if err != nil {
		t.Fatal(err)
	}
	if got := sb.Agents[0].Access.CanMessage; !slices.Equal(got, []string{"c", "p"}) {
		t.Error(got)
	}
	if sb.Serve.URL != "http://127.0.0.1:7443" || sb.Peers[0].URL != "https://x.example:7443" || sb.Peers[0].Transport != "grpc" {
		t.Errorf("%+v %+v", sb.Serve, sb.Peers)
	}
	t.Setenv("TOKEN", "short")
	if _, err := sb.Serve.Tokens(); err == nil {
		t.Error("a short token was accepted")
	}
}

func TestRejects(t *testing.T) {
	for name, c := range map[string]struct{ text, want string }{
		"typo":                {head + "acess='minimal'\n", "unknown setting"},
		"typo in access":      {head + "access={netwrok='none'}\n", "unknown setting"},
		"typo access table":   {head + "[agents.a.access]\nallow_host=['x']\n", "unknown setting"},
		"unknown table":       {head + "[other]\n", "unknown setting"},
		"guard no model":      {head + "[guard]\ntype='llm'\n", "guard.model"},
		"guard empty rules":   {head + "[guard]\ntype='rules'\n", "at least one rule"},
		"guard bad pattern":   {head + "[guard]\ntype='rules'\n[guard.rules]\nblock_text=['(']\n", "block_text"},
		"guard attack weak":   {head + "[guard]\ntype='llm'\nmodel='claude-haiku-5-5'\n[guard.actions]\nattack='warn'\n", "only agentos dev"},
		"guard ignored key":   {head + "[guard]\ntype='rules'\nmodel='x'\n[guard.rules]\nmax_messages_min=1\n", "only applies"},
		"guard and guards":    {head + "[guard]\ntype='rules'\n[guard.rules]\nmax_messages_min=1\n[[guards]]\nname='x'\ntype='rules'\n", "not both"},
		"two goal keepers":    {head + "[[guards]]\nname='x'\ntype='llm'\nmodel='m'\n[[guards]]\nname='y'\ntype='llm'\nmodel='m'\n", "goal_keeper"},
		"guard in agent":      {head + "[guard]\ntype='process'\ncode='.'\ncommand=['x']\n", "could then read the guard"},
		"strikes no guard":    {head + "[agents.a.guard]\ndrift_strikes=1\n", "needs a [guard]"},
		"risky unjudged":      {head + "[agents.a.code_execution]\nlevel='isolated'\napproval='risky'\n", "needs an llm or process guard"},
		"code hosts unused":   {head + "[agents.a.code_execution]\nlevel='isolated'\nallow_hosts=['x.com']\n", "only there"},
		"code language":       {head + "[agents.a.code_execution]\nlanguages=['cobol']\n", "languages"},
		"webhook http":        {head + "[notify]\nwebhook='http://x.example/'\n", "https"},
		"model no provider":   {head + "models=['x']\n", "provider/model"},
		"provider unknown":    {head + "models=['zz/x']\n", "provider/model"},
		"two defaults":        {head + "models=['openai/x','p/y']\n[providers.p]\nformat='openai'\nbase_url='https://p.example/v1'\n", "default_provider: required"},
		"default unlisted":    {head + "models=['openai/x']\ndefault_provider='anthropic'\n", "not in this agent's models"},
		"limit no price":      {head + "models=['openai/x']\nmax_spend_usd=1\n", "needs a price"},
		"limit any model":     {head + "models=['openai/*']\nmax_spend_usd=1\n", "needs a price"},
		"key over http":       {head + "[providers.p]\nformat='openai'\nbase_url='http://p.example/v1'\nkey_env='K'\n", "use https"},
		"key pasted":          {head + "[providers.p]\nformat='openai'\nbase_url='https://p.example/v1'\nkey_env='sk-abc-123'\n", "name of an environment variable"},
		"provider format":     {head + "[providers.p]\nformat='x'\nbase_url='https://p.example'\n", "format"},
		"provider typo":       {head + "[providers.p]\nformat='openai'\nbase_ulr='https://p.example'\n", "unknown setting"},
		"message unknown":     {head + "access={can_message=['b']}\n", "no agent or peer named"},
		"message itself":      {head + "access={can_message=['a']}\n", "itself"},
		"mount over sdk":      {head + "access={mounts=['./data:/opt/agentos:ro']}\n", "reserved"},
		"profile":             {head + "access='root'\n", "unknown profile"},
		"network":             {head + "access={network='host'}\n", "use none"},
		"hosts without list":  {head + "access={allow_hosts=['x.com']}\n", "only applies"},
		"hosts when open":     {head + "access={profile='elevated',allow_hosts=['x.com']}\n", "only applies"},
		"host url":            {head + "access={network='allowlist',allow_hosts=['https://x.com']}\n", "host name only"},
		"bare wildcard":       {head + "access={network='allowlist',allow_hosts=['*']}\n", "not a valid host"},
		"zero cpu":            {head + "access={cpus=0}\n", "cpus"},
		"nan cpu":             {head + "access={cpus=nan}\n", "cpus"},
		"zero memory":         {head + "access={memory_mb=0}\n", "memory_mb"},
		"unlimited pids":      {head + "access={pids=-1}\n", "pids"},
		"mount root":          {head + "access={mounts=['/:/host:ro']}\n", "own data"},
		"mount state":         {head + "access={mounts=['../state:/s:ro']}\n", "own data"},
		"mount via symlink":   {head + "access={mounts=['./sneaky:/s:ro']}\n", "own data"},
		"mount over vm tool":  {head + "access={mounts=['./data:/opt/agentos-vm:ro']}\n", "reserved"},
		"isolation typo":      {head + "access={isolation='vm'}\n", "use container, microvm"},
		"small microvm":       {head + "access={isolation='microvm',memory_mb=128}\n", "at least 256"},
		"small code microvm":  {head + "code_execution={level='isolated',isolation='microvm',memory_mb=128}\n", "at least 256"},
		"kube with isolation": {head + "access={isolation='microvm'}\n" + kube, "runtime_class"},
		"kube bad runtime":    {head + kube + "runtime_class='-x'\n", "runtime_class"},
		"mount over agent":    {head + "access={mounts=['./data:/agent/x:rw']}\n", "reserved"},
		"mount dotdot":        {head + "access={mounts=['./data:/x/../agent:rw']}\n", "clean"},
		"mount device":        {head + "access={mounts=['/dev/null:/x:rw']}\n", "not a file or folder"},
		"code is state":       {head + "code='../state'\n", "own data"},
		"image flag":          {head + "image='--privileged'\n", "invalid"},
		"env name":            {head + "env={'A=B'='c'}\n", "invalid variable"},
		"bad name":            {strings.Replace(head, "'s'", "'../x'", 1), "not a valid name"},
		"serve in the clear":  {serve("listen='0.0.0.0:7443'\nurl='https://x.example'"), "tls_cert and tls_key are required"},
		"serve without url":   {serve("listen='127.0.0.1'"), "address and port"},
		"serve no callers":    {strings.Split(serve("listen='127.0.0.1:1'"), "[serve.callers]")[0], "at least one caller"},
		"serve no text":       {strings.Replace(serve("listen='127.0.0.1:1'"), "description='d'", "", 1), "description"},
		"caller named agent":  {serve("listen='127.0.0.1:1'") + "a='X'\n", "an agent here has that name"},
		"peer in the clear":   {head + "[[peers]]\nname='p'\nurl='http://x.example'\n", "https://"},
		"kube no context":     {head + "[kubernetes]\nnamespace='n'\nregistry='r/x'\n", "kubernetes.context"},
		"kube with mounts":    {head + "access={mounts=['./data:/data:ro']}\n" + kube, "mounts"},
		"kube with pids":      {head + "access={pids=5}\n" + kube, "pids"},
		"kube with env":       {head + "access={env_from_host=['X']}\n" + kube, "env_from_host"},
		"kube code files":     {head + "code_execution={level='workspace'}\n" + kube, "isolated"},
		"kube bad registry":   {head + strings.Replace(kube, "r.example/x", "-x", 1), "kubernetes.registry"},
		"peer named agent":    {head + "[[peers]]\nname='a'\nurl='https://x.example'\n", "used twice"},
		"peer card unpinned":  {head + "[[peers]]\nname='p'\nurl='https://x.example'\ncard_url='https://x.example/c'\n", "go together"},
		"peer grpc with path": {head + "[[peers]]\nname='p'\nurl='https://x.example/a'\n", "has no path"},
		"reserved agent":      {strings.Replace(head, "agents.a", "agents.human", 1), "not a valid name"},
		"no goal":             {strings.Replace(head, "'g'", "' '", 1), "goal"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := load(t, c.text)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want error with %q, got %v", c.want, err)
			}
		})
	}
}

func TestCanMessage(t *testing.T) {
	sb, err := load(t, head+"[agents.b]\ncommand=['x']\naccess='standard'\n[agents.c]\ncommand=['x']\naccess={profile='standard',can_message=[]}\n[agents.d]\ncommand=['x']\naccess={can_message=['a','a']}\n")
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"", "a c d", "", "a"} {
		if got := strings.Join(sb.Agents[i].Access.CanMessage, " "); got != want {
			t.Errorf("%s can message %q, want %q", sb.Agents[i].Name, got, want)
		}
	}
}

func TestAllows(t *testing.T) {
	var a Access
	a.Network = "allowlist"
	for _, s := range []string{"api.example.com", "*.files.com", "db.example.com:8443"} {
		r, err := parseHostRule(s)
		if err != nil {
			t.Fatal(err)
		}
		a.AllowHosts = append(a.AllowHosts, r)
	}
	for _, c := range []struct {
		host string
		port int
		want bool
	}{
		{"api.example.com", 443, true}, {"api.example.com", 80, true}, {"api.example.com", 22, false},
		{"xapi.example.com", 443, false}, {"api.example.com.evil.com", 443, false}, {"example.com", 443, false},
		{"a.files.com", 443, true}, {"a.b.files.com", 443, true}, {"files.com", 443, false}, {"evilfiles.com", 443, false},
		{"db.example.com", 8443, true}, {"db.example.com", 443, false}, {"127.0.0.1", 80, false},
	} {
		if got := a.Allows(c.host, c.port); got != c.want {
			t.Errorf("%s:%d = %v, want %v", c.host, c.port, got, c.want)
		}
	}
}

func TestGuardDefaults(t *testing.T) {
	sb, err := load(t, head+"access='standard'\n[agents.a.guard]\ndrift_strikes=1\n[guard]\ntype='llm'\nmodel='claude-haiku-5-5'\n")
	if err != nil {
		t.Fatal(err)
	}
	g, a := sb.Guards[0], sb.Agents[0]
	if g.Provider != "anthropic" || !g.GoalKeeper || g.Actions.Attack != "stop" || g.Actions.DriftStrikes != 2 || g.Actions.StrikesFor("a") != 1 {
		t.Errorf("%+v", g)
	}
	if a.CodeExecution.Level != "isolated" || a.CodeExecution.Approval != "risky" {
		t.Errorf("%+v", a.CodeExecution)
	}
	if sb, err = load(t, head+"access='standard'\n"); err != nil || sb.Agents[0].CodeExecution.Approval != "always" {
		t.Errorf("with nothing to judge code, a human must: %+v %v", sb, err)
	}
	if sb, err = load(t, head); err != nil || sb.Agents[0].CodeExecution.Level != "off" {
		t.Errorf("code must be off by default: %+v %v", sb, err)
	}
}

func TestSnapshotsAndWorkspaceLimit(t *testing.T) {
	sb, err := load(t, head)
	if err != nil || sb.Snapshots.Every != 5*time.Minute || sb.Snapshots.Keep != 5 || sb.Agents[0].Access.WorkspaceMB != 0 {
		t.Errorf("%+v", err)
	}
	sb, err = load(t, head+"access={workspace_mb=50}\n[snapshots]\nevery='off'\n")
	if err != nil || sb.Snapshots.Every != 0 || sb.Agents[0].Access.WorkspaceMB != 50 {
		t.Errorf("%+v", err)
	}
	for _, bad := range []string{"access={workspace_mb=0}", "[snapshots]\nevery='1s'", "[snapshots]\nevery='often'", "[snapshots]\nkeep=0",
		"[snapshots]\nevery='off'\nkeep=2", "[snapshots]\nevry='1m'",
		"access={workspace_mb=5}\n[kubernetes]\ncontext='c'\nnamespace='n'\nregistry='r'"} {
		if _, err := load(t, head+bad+"\n"); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
