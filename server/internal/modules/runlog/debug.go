package runlog

import (
	"sync"
)

// debugKey 不同用户可能存在同名链，按 username+chainId 隔离广播与存储。
func debugKey(username, chainId string) string {
	return username + "\x00" + chainId
}

// localDebugBus 进程内调试事件总线，宿主未注入跨副本实现时的默认总线。
// 订阅方就是本进程的 WebSocket 调试连接。
type localDebugBus struct {
	mu   sync.RWMutex
	subs map[string][]*debugSubscriber
}

type debugSubscriber struct {
	fn func(data map[string]interface{})
}

func newLocalDebugBus() *localDebugBus {
	return &localDebugBus{subs: make(map[string][]*debugSubscriber)}
}

// Publish 分发必须持读锁：stop 在写锁内移除后才返回，若锁外分发，
// 会与订阅方 stop 后 close(channel) 竞态产生 send on closed channel panic。
func (b *localDebugBus) Publish(username, chainId string, data map[string]interface{}) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, s := range b.subs[debugKey(username, chainId)] {
		s.fn(data)
	}
}

func (b *localDebugBus) Subscribe(username, chainId string, fn func(data map[string]interface{})) func() {
	key := debugKey(username, chainId)
	s := &debugSubscriber{fn: fn}
	b.mu.Lock()
	b.subs[key] = append(b.subs[key], s)
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			subs := b.subs[key]
			for i, cur := range subs {
				if cur == s {
					b.subs[key] = append(subs[:i], subs[i+1:]...)
					break
				}
			}
			if len(b.subs[key]) == 0 {
				delete(b.subs, key)
			}
		})
	}
}
