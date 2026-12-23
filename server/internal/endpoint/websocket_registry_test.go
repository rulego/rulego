package endpoint

import (
	"testing"

	endpointApi "github.com/rulego/rulego/api/types/endpoint"
)

// 同 clientId 重连后，旧连接迟到的断开事件不得误删新连接的登记
func TestWsClientRegistry_StaleDisconnectIgnored(t *testing.T) {
	r := newWsClientRegistry()
	exA := &endpointApi.Exchange{}
	exB := &endpointApi.Exchange{}

	chA := make(chan map[string]interface{}, 1)
	if old := r.replace("client-1", chA, func() {}, exA); old != nil {
		t.Fatal("first replace should return nil")
	}
	chB := make(chan map[string]interface{}, 1)
	old := r.replace("client-1", chB, func() {}, exB)
	if old == nil || old.dataCh != chA {
		t.Fatal("second replace should return the first entry")
	}
	// 旧连接 A 的断开先到：登记已属于 B，不能清理
	if e, ok := r.remove("client-1", exA); ok {
		t.Fatalf("stale disconnect should be ignored, got %v", e.dataCh)
	}
	// 新连接 B 的断开：正常清理
	if e, ok := r.remove("client-1", exB); !ok || e.dataCh != chB {
		t.Fatalf("owner disconnect should remove b, got (%v,%v)", e.dataCh, ok)
	}
	if _, ok := r.remove("client-1", exB); ok {
		t.Fatal("remove after cleanup should be no-op")
	}
}
