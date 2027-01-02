package registry

import (
	"testing"
	"time"

	"github.com/Mic92/gitea-mq/internal/github"
)

func TestIdlePollInterval_GithubDefault(t *testing.T) {
	deps := &Deps{PollInterval: 30 * time.Second}
	if got := deps.idlePollInterval(github.NewForge(nil, "", nil).Capabilities()); got != 15*time.Minute {
		t.Errorf("idlePollInterval = %v, want 15m", got)
	}
}
