package store

import (
	"errors"
	"fmt"
	"os"
	"testing"
)

func TestIsRuleChainNotFound(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"内置文件存储", fmt.Errorf("open %s: %w", "x.json", os.ErrNotExist), true},
		{"自定义存储哨兵", fmt.Errorf("chain c1: %w", ErrRuleChainNotFound), true},
		{"其他错误", errors.New("db unavailable"), false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := IsRuleChainNotFound(c.err); got != c.want {
			t.Errorf("%s: IsRuleChainNotFound = %v, want %v", c.name, got, c.want)
		}
	}
}
