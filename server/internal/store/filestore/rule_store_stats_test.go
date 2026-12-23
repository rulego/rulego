package filestore

import (
	"testing"
)

func TestRuleStore_Stats(t *testing.T) {
	store := newTestRuleStore(t, "nina")
	save := func(dsl string) {
		t.Helper()
		if err := store.Save("nina", extractID(t, []byte(dsl)), []byte(dsl)); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}
	save(`{"ruleChain":{"id":"root-a","name":"A","root":true,"disabled":false,"additionalInfo":{"category":" ops "}},"metadata":{"nodes":[]}}`)
	save(`{"ruleChain":{"id":"sub-b","name":"B","root":false,"disabled":true,"additionalInfo":{"category":"ops"}},"metadata":{"nodes":[]}}`)
	save(`{"ruleChain":{"id":"plain","name":"C","root":false,"disabled":false,"additionalInfo":{}},"metadata":{"nodes":[]}}`)
	save(`{"ruleChain":{"id":"sys","name":"S","root":true,"additionalInfo":{"systemAgent":true,"category":"sys"}},"metadata":{"nodes":[]}}`)

	stats, err := store.Stats("nina")
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Total != 3 || stats.Disabled != 1 || stats.Root != 1 || stats.Sub != 2 {
		t.Errorf("stats = %+v, want total=3 disabled=1 root=1 sub=2", stats)
	}
	if stats.Categories["ops"] != 2 || len(stats.Categories) != 1 {
		t.Errorf("categories = %v, want only ops=2", stats.Categories)
	}
}
