package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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

func TestRejects(t *testing.T) {
	for name, c := range map[string]struct{ text, want string }{
		"typo":               {head + "acess='minimal'\n", "unknown setting"},
		"typo in access":     {head + "access={netwrok='none'}\n", "unknown setting"},
		"typo access table":  {head + "[agents.a.access]\nallow_host=['x']\n", "unknown setting"},
		"unknown table":      {head + "[other]\n", "unknown setting"},
		"unenforced guard":   {head + "[guard]\ntype='llm'\n", "not built yet"},
		"model no provider":  {head + "models=['x']\n", "provider/model"},
		"provider unknown":   {head + "models=['zz/x']\n", "provider/model"},
		"two defaults":       {head + "models=['openai/x','p/y']\n[providers.p]\nformat='openai'\nbase_url='https://p.example/v1'\n", "default_provider: required"},
		"default unlisted":   {head + "models=['openai/x']\ndefault_provider='anthropic'\n", "not in this agent's models"},
		"limit no price":     {head + "models=['openai/x']\nmax_spend_usd=1\n", "needs a price"},
		"limit any model":    {head + "models=['openai/*']\nmax_spend_usd=1\n", "needs a price"},
		"key over http":      {head + "[providers.p]\nformat='openai'\nbase_url='http://p.example/v1'\nkey_env='K'\n", "use https"},
		"key pasted":         {head + "[providers.p]\nformat='openai'\nbase_url='https://p.example/v1'\nkey_env='sk-abc-123'\n", "name of an environment variable"},
		"provider format":    {head + "[providers.p]\nformat='x'\nbase_url='https://p.example'\n", "format"},
		"provider typo":      {head + "[providers.p]\nformat='openai'\nbase_ulr='https://p.example'\n", "unknown setting"},
		"message unknown":    {head + "access={can_message=['b']}\n", "no agent named"},
		"message itself":     {head + "access={can_message=['a']}\n", "itself"},
		"mount over sdk":     {head + "access={mounts=['./data:/opt/agentos:ro']}\n", "reserved"},
		"profile":            {head + "access='root'\n", "unknown profile"},
		"network":            {head + "access={network='host'}\n", "use none"},
		"hosts without list": {head + "access={allow_hosts=['x.com']}\n", "only applies"},
		"hosts when open":    {head + "access={profile='elevated',allow_hosts=['x.com']}\n", "only applies"},
		"host url":           {head + "access={network='allowlist',allow_hosts=['https://x.com']}\n", "host name only"},
		"bare wildcard":      {head + "access={network='allowlist',allow_hosts=['*']}\n", "not a valid host"},
		"zero cpu":           {head + "access={cpus=0}\n", "cpus"},
		"nan cpu":            {head + "access={cpus=nan}\n", "cpus"},
		"zero memory":        {head + "access={memory_mb=0}\n", "memory_mb"},
		"unlimited pids":     {head + "access={pids=-1}\n", "pids"},
		"mount root":         {head + "access={mounts=['/:/host:ro']}\n", "own data"},
		"mount state":        {head + "access={mounts=['../state:/s:ro']}\n", "own data"},
		"mount via symlink":  {head + "access={mounts=['./sneaky:/s:ro']}\n", "own data"},
		"mount over agent":   {head + "access={mounts=['./data:/agent/x:rw']}\n", "reserved"},
		"mount dotdot":       {head + "access={mounts=['./data:/x/../agent:rw']}\n", "clean"},
		"mount device":       {head + "access={mounts=['/dev/null:/x:rw']}\n", "not a file or folder"},
		"code is state":      {head + "code='../state'\n", "own data"},
		"image flag":         {head + "image='--privileged'\n", "invalid"},
		"env name":           {head + "env={'A=B'='c'}\n", "invalid variable"},
		"bad name":           {strings.Replace(head, "'s'", "'../x'", 1), "not a valid name"},
		"reserved agent":     {strings.Replace(head, "agents.a", "agents.human", 1), "not a valid name"},
		"no goal":            {strings.Replace(head, "'g'", "' '", 1), "goal"},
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
