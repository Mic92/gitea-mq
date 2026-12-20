package config

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Mic92/gitea-mq/internal/forge"
)

func TestParseRepos_TagsForgeKind(t *testing.T) {
	got, err := parseRepos("org/app, org/lib", forge.KindGitea)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
	for _, r := range got {
		if r.Forge != forge.KindGitea {
			t.Errorf("%s: Forge = %q, want gitea", r, r.Forge)
		}
	}
	if got[0].String() != "gitea:org/app" {
		t.Errorf("String() = %q, want gitea:org/app", got[0].String())
	}
}

func TestParseRepos_Invalid(t *testing.T) {
	if _, err := parseRepos("noslash", forge.KindGitea); err == nil {
		t.Fatal("expected error for missing slash")
	}
}

// setEnv resets every GITEA_MQ_* variable and applies the given map so each
// subtest starts from a known-empty environment.
func setEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GITEA_MQ_") {
			t.Setenv(k, "")
		}
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
}

var baseEnv = map[string]string{
	"GITEA_MQ_DATABASE_URL": "postgres://x",
	"GITEA_MQ_EXTERNAL_URL": "https://mq.example.com",
}

func with(extra map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range baseEnv {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

var giteaEnv = with(map[string]string{
	"GITEA_MQ_GITEA_URL":      "https://gitea",
	"GITEA_MQ_GITEA_TOKEN":    "t",
	"GITEA_MQ_WEBHOOK_SECRET": "s",
	"GITEA_MQ_REPOS":          "o/r",
})

func TestLoad_BatchMax(t *testing.T) {
	setEnv(t, giteaEnv)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BatchMax != 1 || cfg.BisectMaxSteps != 0 || cfg.BatchJoinWindow != 0 {
		t.Fatalf("defaults: BatchMax=%d BisectMaxSteps=%d BatchJoinWindow=%v", cfg.BatchMax, cfg.BisectMaxSteps, cfg.BatchJoinWindow)
	}

	t.Setenv("GITEA_MQ_BATCH_MAX", "0")
	t.Setenv("GITEA_MQ_BISECT_MAX_STEPS", "5")
	t.Setenv("GITEA_MQ_BATCH_JOIN_WINDOW", "90s")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BatchMax != 0 || cfg.BisectMaxSteps != 5 || cfg.BatchJoinWindow != 90*time.Second {
		t.Fatalf("override: BatchMax=%d BisectMaxSteps=%d BatchJoinWindow=%v", cfg.BatchMax, cfg.BisectMaxSteps, cfg.BatchJoinWindow)
	}

	t.Setenv("GITEA_MQ_BATCH_MAX", "-1")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for negative BATCH_MAX")
	}
}

func TestLoad_LabelPrefix(t *testing.T) {
	setEnv(t, giteaEnv)
	for _, tc := range []struct{ env, want string }{
		{"", "mq/"},
		{"queue/", "queue/"},
		{"none", ""},
	} {
		t.Setenv("GITEA_MQ_LABEL_PREFIX", tc.env)
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.LabelPrefix != tc.want {
			t.Errorf("GITEA_MQ_LABEL_PREFIX=%q: LabelPrefix = %q, want %q", tc.env, cfg.LabelPrefix, tc.want)
		}
	}
}

// The state-label sync strips anything under LabelPrefix, so such a label
// would be removed on every poll.
func TestLoad_LabelCollisions(t *testing.T) {
	for _, tc := range []struct {
		env     map[string]string
		wantErr bool
	}{
		{map[string]string{"GITEA_MQ_PRIORITY_LABEL": "urgent"}, false},
		{map[string]string{"GITEA_MQ_PRIORITY_LABEL": "MQ/urgent"}, true},
		{map[string]string{"GITEA_MQ_MERGE_LABEL": "mq/merge"}, true},
		{map[string]string{"GITEA_MQ_MERGE_LABEL": "mq/merge", "GITEA_MQ_LABEL_PREFIX": "none"}, false},
	} {
		env := maps.Clone(giteaEnv)
		for k, v := range tc.env {
			env[k] = v
		}
		setEnv(t, env)
		_, err := Load()
		if (err != nil) != tc.wantErr {
			t.Errorf("%v: err = %v, wantErr %v", tc.env, err, tc.wantErr)
		}
	}
}

func TestLoad_NoForgeFails(t *testing.T) {
	setEnv(t, baseEnv)
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "no forge configured") {
		t.Fatalf("expected no-forge error, got %v", err)
	}
}

func TestLoad_GithubOnlyOK(t *testing.T) {
	setEnv(t, with(map[string]string{
		"GITEA_MQ_GITHUB_APP_ID":         "12345",
		"GITEA_MQ_GITHUB_PRIVATE_KEY":    "-----BEGIN PRIVATE KEY-----\nfake\n-----END PRIVATE KEY-----",
		"GITEA_MQ_GITHUB_WEBHOOK_SECRET": "ghsecret",
		"GITEA_MQ_GITHUB_REPOS":          "org/app",
		"GITEA_MQ_GITHUB_ALLOWED_OWNERS": "org, other",
	}))

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Gitea != nil {
		t.Error("expected Gitea nil when GITEA_URL unset")
	}
	if cfg.Github == nil || cfg.Github.AppID != 12345 {
		t.Fatalf("Github = %+v", cfg.Github)
	}
	if len(cfg.Github.Repos) != 1 || cfg.Github.Repos[0].Forge != forge.KindGithub {
		t.Errorf("Github.Repos = %+v, want one github ref", cfg.Github.Repos)
	}
	if !slices.Equal(cfg.Github.AllowedOwners, []string{"org", "other"}) {
		t.Errorf("Github.AllowedOwners = %v", cfg.Github.AllowedOwners)
	}
	// PollInterval inherits the global default.
	if cfg.Github.PollInterval != 30*time.Second {
		t.Errorf("Github.PollInterval = %v, want 30s (inherited)", cfg.Github.PollInterval)
	}
}

func TestLoad_GithubAppIDWithoutKeyFails(t *testing.T) {
	setEnv(t, with(map[string]string{
		"GITEA_MQ_GITHUB_APP_ID":         "12345",
		"GITEA_MQ_GITHUB_WEBHOOK_SECRET": "s",
	}))
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GITEA_MQ_GITHUB_PRIVATE_KEY") {
		t.Fatalf("expected missing private key error, got %v", err)
	}
}

func TestLoad_GithubPrivateKeyFile(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(keyPath, []byte("PEMDATA"), 0o600); err != nil {
		t.Fatal(err)
	}
	setEnv(t, with(map[string]string{
		"GITEA_MQ_GITHUB_APP_ID":           "1",
		"GITEA_MQ_GITHUB_PRIVATE_KEY_FILE": keyPath,
		"GITEA_MQ_GITHUB_WEBHOOK_SECRET":   "s",
	}))

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if string(cfg.Github.PrivateKey) != "PEMDATA" {
		t.Errorf("PrivateKey = %q, want PEMDATA", cfg.Github.PrivateKey)
	}
}

func TestLoad_IdlePollIntervalDefaultAndOverride(t *testing.T) {
	setEnv(t, with(map[string]string{
		"GITEA_MQ_GITEA_URL":      "https://gitea.example.com/",
		"GITEA_MQ_GITEA_TOKEN":    "tok",
		"GITEA_MQ_WEBHOOK_SECRET": "sec",
		"GITEA_MQ_REPOS":          "org/app",
	}))
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.IdlePollInterval != 15*time.Minute {
		t.Errorf("IdlePollInterval = %v, want 15m default", cfg.IdlePollInterval)
	}

	setEnv(t, with(map[string]string{
		"GITEA_MQ_GITEA_URL":          "https://gitea.example.com/",
		"GITEA_MQ_GITEA_TOKEN":        "tok",
		"GITEA_MQ_WEBHOOK_SECRET":     "sec",
		"GITEA_MQ_REPOS":              "org/app",
		"GITEA_MQ_IDLE_POLL_INTERVAL": "3m",
	}))
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.IdlePollInterval != 3*time.Minute {
		t.Errorf("IdlePollInterval = %v, want 3m", cfg.IdlePollInterval)
	}
}

func TestLoad_GithubPollIntervalOverride(t *testing.T) {
	setEnv(t, with(map[string]string{
		"GITEA_MQ_GITHUB_APP_ID":         "1",
		"GITEA_MQ_GITHUB_PRIVATE_KEY":    "k",
		"GITEA_MQ_GITHUB_WEBHOOK_SECRET": "s",
		"GITEA_MQ_POLL_INTERVAL":         "1m",
		"GITEA_MQ_GITHUB_POLL_INTERVAL":  "5s",
	}))

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Github.PollInterval != 5*time.Second {
		t.Errorf("Github.PollInterval = %v, want 5s", cfg.Github.PollInterval)
	}
	if cfg.PollInterval != time.Minute {
		t.Errorf("PollInterval = %v, want 1m", cfg.PollInterval)
	}
}

func TestLoad_GiteaOnlyStillWorks(t *testing.T) {
	setEnv(t, with(map[string]string{
		"GITEA_MQ_GITEA_URL":      "https://gitea.example.com/",
		"GITEA_MQ_GITEA_TOKEN":    "tok",
		"GITEA_MQ_WEBHOOK_SECRET": "sec",
		"GITEA_MQ_REPOS":          "org/app",
	}))

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Github != nil {
		t.Error("expected Github nil")
	}
	if cfg.Gitea == nil || cfg.Gitea.URL != "https://gitea.example.com" {
		t.Fatalf("Gitea = %+v", cfg.Gitea)
	}
	if len(cfg.Repos()) != 1 || cfg.Repos()[0].Forge != forge.KindGitea {
		t.Errorf("Repos() = %+v", cfg.Repos())
	}
}

func TestLoad_SecretFromFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setEnv(t, with(map[string]string{
		"GITEA_MQ_GITEA_URL":        "https://gitea.example.com",
		"GITEA_MQ_GITEA_TOKEN_FILE": path,
		"GITEA_MQ_WEBHOOK_SECRET":   "sec",
		"GITEA_MQ_REPOS":            "org/app",
	}))
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Gitea.Token != "tok" {
		t.Errorf("Token = %q, want tok", cfg.Gitea.Token)
	}
}

func TestLoad_TargetBranches(t *testing.T) {
	setEnv(t, giteaEnv)
	t.Setenv("GITEA_MQ_TARGET_BRANCHES", "")
	cfg, err := Load()
	if err != nil || len(cfg.TargetBranches) != 0 {
		t.Fatalf("default: %+v %v", cfg, err)
	}
	t.Setenv("GITEA_MQ_TARGET_BRANCHES", "main, release/stable")
	cfg, err = Load()
	if err != nil || !slices.Equal(cfg.TargetBranches, []string{"main", "release/stable"}) {
		t.Fatalf("targets: %+v %v", cfg, err)
	}
	t.Setenv("GITEA_MQ_TARGET_BRANCHES", " , ")
	if _, err := Load(); err == nil {
		t.Fatal("a nonempty value without branch names must fail")
	}
}

func TestLoad_BatchLinear(t *testing.T) {
	setEnv(t, giteaEnv)
	t.Setenv("GITEA_MQ_BATCH_MAX", "5")
	cfg, err := Load()
	if err != nil || cfg.BatchLinear {
		t.Fatalf("default BatchLinear = %v, err %v", cfg.BatchLinear, err)
	}
	t.Setenv("GITEA_MQ_BATCH_LINEAR", "true")
	if cfg, err = Load(); err != nil || !cfg.BatchLinear {
		t.Fatalf("BatchLinear = %v, err %v", cfg.BatchLinear, err)
	}
	// Linear history is built by the batch engine only.
	t.Setenv("GITEA_MQ_BATCH_MAX", "1")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GITEA_MQ_BATCH_LINEAR") {
		t.Fatalf("BATCH_MAX=1 with linear: err = %v", err)
	}
}
