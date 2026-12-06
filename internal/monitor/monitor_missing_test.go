package monitor_test

import (
	"slices"
	"testing"

	"github.com/Mic92/gitea-mq/internal/monitor"
	"github.com/Mic92/gitea-mq/internal/store/pg"
)

func TestMissingRequired(t *testing.T) {
	statuses := []pg.CheckStatus{
		{Context: "ci/build", State: pg.CheckStateSuccess},
		{Context: "test-plan / test-plan (pull_request)", State: pg.CheckStatePending},
	}
	cases := []struct {
		name     string
		required []string
		want     []string
	}{
		{"all reported", []string{"ci/build"}, nil},
		{"glob matches", []string{"test-plan / test-plan (*)"}, nil},
		{"absent exact", []string{"ci/build", "ci/lint"}, []string{"ci/lint"}},
		{"absent glob", []string{"other / job (*)"}, []string{"other / job (*)"}},
		{"none required", nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := monitor.MissingRequired(statuses, c.required); !slices.Equal(got, c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}
