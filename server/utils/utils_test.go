package utils

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsSafeId(t *testing.T) {
	cases := []struct {
		id string
		ok bool
	}{
		{"chain-a", true},
		{"模型1.json", true},
		{"", false},
		{"a/b", false},
		{`a\b`, false},
		{"a..b", false},
		{"..", false},
		{string(make([]byte, 257)), false},
	}
	for _, c := range cases {
		if got := IsSafeId(c.id); got != c.ok {
			t.Errorf("IsSafeId(%q) = %v, want %v", c.id, got, c.ok)
		}
	}
}

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "data.json")
	if err := WriteFileAtomic(path, []byte("v1"), 0o644); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "v1" {
		t.Fatalf("read back: %v %q", err, b)
	}
	// 覆盖写不残留临时文件
	if err := WriteFileAtomic(path, []byte("v2"), 0o644); err != nil {
		t.Fatalf("second write: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("temp file left behind: %d entries", len(entries))
	}
}
