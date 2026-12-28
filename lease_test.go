package sync

import (
	"context"
	"testing"
	"time"
)

func TestLeaseDone(t *testing.T) {
	c := testRedis(t)
	m, ok := NewRedisSync(c).NewMutex("lease", LockTimeout(time.Second), WaitRetry(50*time.Millisecond)).(LeaseMutexer)
	if !ok {
		t.Fatal("Redis 锁未实现 LeaseMutexer")
	}
	closed := func(done <-chan struct{}) {
		t.Helper()
		select {
		case <-done:
		default:
			t.Fatal("未持锁时通道应已关闭")
		}
	}
	closed(m.Done())
	ctx, cancel := context.WithCancel(context.Background())
	err := m.LockWait(ctx)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	first := m.Done()
	if first == nil || m.Lock() != ErrLockFailed || first != m.Done() {
		t.Fatal("重复加锁改变了当前通知通道")
	}
	select {
	case <-first:
		t.Fatal("等待上下文取消不应结束已获得的租期")
	default:
	}
	if err := m.Unlock(); err != nil {
		t.Fatal(err)
	}
	closed(first)
	closed(m.Done())
	if err := m.Lock(); err != nil {
		t.Fatal(err)
	}
	second := m.Done()
	if second == first {
		t.Fatal("再次加锁复用了旧通道")
	}
	select {
	case <-second:
		t.Fatal("新租期已结束")
	default:
	}
	if err := c.Set(context.Background(), "synclock:lease", "next", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-second:
	case <-time.After(2 * time.Second):
		t.Fatal("持有者被替换后未通知")
	}
	if err := m.Unlock(); err != ErrUnlockFailed {
		t.Fatal("丢锁后解锁应失败", err)
	}
	if c.Get(context.Background(), "synclock:lease").Val() != "next" {
		t.Fatal("影响了后继持有者")
	}
}

// 续期间隔不能整除租期时，也应在租期届满时通知，不等下个续期周期。
func TestLeaseDoneOnRedisFailure(t *testing.T) {
	c := testRedis(t)
	m := NewRedisSync(c).NewMutex("outage", LockTimeout(600*time.Millisecond), WaitRetry(500*time.Millisecond)).(LeaseMutexer)
	if err := m.Lock(); err != nil {
		t.Fatal(err)
	}
	done := m.Done()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(850 * time.Millisecond):
		t.Fatal("Redis 不可用，租期届满后仍未通知")
	}
	if err := m.Unlock(); err == nil {
		t.Fatal("释放失败不应被隐藏")
	}
}
