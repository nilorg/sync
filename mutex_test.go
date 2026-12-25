package sync

import (
	"context"
	"fmt"
	"io/ioutil"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"
)

// testRedis 为测试和基准测试启动独立 Redis，不接触本机已有实例。
func testRedis(t testing.TB) *redis.Client {
	t.Helper()
	bin, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server is required for Redis integration tests")
	}
	dir, err := ioutil.TempDir("", "nilorg-sync-")
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "redis.sock")
	t.Cleanup(func() { _ = os.Remove(socket); _ = os.Remove(dir) })
	cmd := exec.Command(bin, "--port", "0", "--unixsocket", socket, "--dir", dir, "--save", "", "--appendonly", "no")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	c := redis.NewClient(&redis.Options{Network: "unix", Addr: socket, MaxRetries: -1})
	t.Cleanup(func() { _ = c.Close() })
	deadline := time.Now().Add(3 * time.Second)
	for c.Ping(context.Background()).Err() != nil {
		if time.Now().After(deadline) {
			t.Fatal("Redis did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return c
}

// TestRedisMutex 验证互斥、重复释放和同一对象重新加锁时的持有者隔离。
func TestRedisMutex(t *testing.T) {
	ctx := context.Background()
	c := testRedis(t)
	m := NewRedisSync(c).NewMutex("key")
	var previous string
	for i := 0; i < 2; i++ {
		if err := m.Lock(); err != nil {
			t.Fatal(err)
		}
		owner, err := c.Get(ctx, "synclock:key").Result()
		if err != nil || owner == previous {
			t.Fatal("missing or reused owner", err)
		}
		previous = owner
		if err := m.Lock(); err != ErrLockFailed {
			t.Fatal("recursive lock", err)
		}
		if err := m.Unlock(); err != nil {
			t.Fatal(err)
		}
		if err := m.Unlock(); err != ErrUnlockFailed {
			t.Fatal("duplicate unlock", err)
		}
	}
}

// TestRedisMutexRenewal 复现续期缩短租期及旧持有者改变后继锁的故障。
func TestRedisMutexRenewal(t *testing.T) {
	ctx := context.Background()
	c := testRedis(t)
	rs := NewRedisSync(c, LockTimeout(4*time.Second), WaitRetry(100*time.Millisecond))
	t.Run("full TTL", func(t *testing.T) {
		m := rs.NewMutex("renew")
		if err := m.Lock(); err != nil {
			t.Fatal(err)
		}
		defer m.Unlock()
		if err := c.PExpire(ctx, "synclock:renew", time.Second).Err(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(250 * time.Millisecond)
		if ttl := c.PTTL(ctx, "synclock:renew").Val(); ttl < 3*time.Second {
			t.Fatalf("renewed TTL = %v", ttl)
		}
	})
	t.Run("successor", func(t *testing.T) {
		m := rs.NewMutex("owner").(*redisMutex)
		if err := m.Lock(); err != nil {
			t.Fatal(err)
		}
		if err := c.Set(ctx, "synclock:owner", "next", time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-m.done:
		case <-time.After(time.Second):
			t.Fatal("renewal did not stop after ownership changed")
		}
		if err := m.Unlock(); err != ErrUnlockFailed {
			t.Fatal("unlock after ownership change", err)
		}
		if ttl := c.PTTL(ctx, "synclock:owner").Val(); ttl < 50*time.Second {
			t.Fatalf("successor TTL = %v", ttl)
		}
	})
}

// TestRedisMutexCleanup 验证解锁失败时续期协程已退出。
func TestRedisMutexCleanup(t *testing.T) {
	c := testRedis(t)
	m := NewRedisSync(c).NewMutex("closed").(*redisMutex)
	if err := m.Lock(); err != nil {
		t.Fatal(err)
	}
	done := m.done
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := m.Unlock(); err == nil {
		t.Fatal("expected Redis release error")
	}
	select {
	case <-done:
	default:
		t.Fatal("renewal still running after failed unlock")
	}
}

// TestRedisMutexIntervals 验证短租期、无效配置以及等待上下文与续期的隔离。
func TestRedisMutexIntervals(t *testing.T) {
	c := testRedis(t)
	rs := NewRedisSync(c)
	for _, ttl := range []time.Duration{-1, 0, time.Microsecond} {
		if err := rs.NewMutex("invalid", LockTimeout(ttl)).Lock(); err == nil {
			t.Fatalf("accepted TTL %v", ttl)
		}
	}
	const ttl = 300 * time.Millisecond
	for _, interval := range []time.Duration{0, ttl, ttl * 2} {
		m := rs.NewMutex("short", LockTimeout(ttl), WaitRetry(interval))
		ctx, cancel := context.WithCancel(context.Background())
		err := m.LockWait(ctx)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(ttl + ttl/2)
		if err := m.Unlock(); err != nil {
			t.Fatalf("interval %v: %v", interval, err)
		}
		if err := m.LockWait(ctx); err != context.Canceled {
			t.Fatalf("accepted canceled wait: %v", err)
		}
	}
}

// TestRedisMutexConcurrentReuse 多个调用者复用同一对象时只能串行进入临界区。
func TestRedisMutexConcurrentReuse(t *testing.T) {
	m := NewRedisSync(testRedis(t), RetryInterval(time.Millisecond)).NewMutex("shared")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	const count = 12
	done := make(chan error, count)
	var inside int32
	for i := 0; i < count; i++ {
		go func() {
			if err := m.LockWait(ctx); err != nil {
				done <- err
				return
			}
			if atomic.AddInt32(&inside, 1) != 1 {
				t.Error("overlapping critical sections")
			}
			time.Sleep(time.Millisecond)
			atomic.AddInt32(&inside, -1)
			done <- m.Unlock()
		}()
	}
	for i := 0; i < count; i++ {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

// BenchmarkRedisMutex 测量非阻塞加锁和释放。
func BenchmarkRedisMutex(b *testing.B) {
	rdb := testRedis(b)
	rs := NewRedisSync(rdb)
	b.ResetTimer()
	m := rs.NewMutex("test_benchmark")
	for i := 0; i < b.N; i++ {
		err := m.Lock()
		if err != nil {
			b.Errorf("Lock: %s", err)
		}
		err = m.Unlock()
		if err != nil {
			b.Errorf("Unlock: %s", err)
		}
	}
}

// TestRedisMutexLockWait 验证阻塞等待、取消和超时。
func TestRedisMutexLockWait(t *testing.T) {
	rdb := testRedis(t)
	rs := NewRedisSync(rdb)

	// 测试成功获取锁
	t.Run("成功获取锁", func(t *testing.T) {
		m := rs.NewMutex("test_lock_wait_success")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		err := m.LockWait(ctx)
		if err != nil {
			t.Errorf("LockWait failed: %v", err)
		}

		err = m.Unlock()
		if err != nil {
			t.Errorf("Unlock failed: %v", err)
		}
	})

	// 测试等待锁释放后成功获取
	t.Run("等待锁释放后成功获取", func(t *testing.T) {
		m1 := rs.NewMutex("test_lock_wait_retry")
		m2 := rs.NewMutex("test_lock_wait_retry")

		// m1 先获取锁
		err := m1.Lock()
		if err != nil {
			t.Errorf("m1 Lock failed: %v", err)
		}

		// 启动一个 goroutine，2秒后释放 m1 的锁
		go func() {
			time.Sleep(2 * time.Second)
			err := m1.Unlock()
			if err != nil {
				t.Errorf("m1 Unlock failed: %v", err)
			}
		}()

		// m2 等待获取锁
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		start := time.Now()
		err = m2.LockWait(ctx)
		duration := time.Since(start)

		if err != nil {
			t.Errorf("m2 LockWait failed: %v", err)
		}

		// 应该等待了大约 2 秒
		if duration < 1*time.Second || duration > 3*time.Second {
			t.Errorf("Expected wait time around 2s, got %v", duration)
		}

		err = m2.Unlock()
		if err != nil {
			t.Errorf("m2 Unlock failed: %v", err)
		}
	})

	// 测试上下文超时
	t.Run("上下文超时", func(t *testing.T) {
		m1 := rs.NewMutex("test_lock_wait_timeout")
		m2 := rs.NewMutex("test_lock_wait_timeout")

		// m1 先获取锁且不释放
		err := m1.Lock()
		if err != nil {
			t.Errorf("m1 Lock failed: %v", err)
		}
		defer m1.Unlock() // 确保测试结束后释放锁

		// m2 尝试获取锁，但设置很短的超时时间
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()

		start := time.Now()
		err = m2.LockWait(ctx)
		duration := time.Since(start)

		if err == nil {
			t.Error("Expected timeout error, but got nil")
		}

		if err != context.DeadlineExceeded {
			t.Errorf("Expected context.DeadlineExceeded, got %v", err)
		}

		// 应该等待了大约 500ms
		if duration < 400*time.Millisecond || duration > 600*time.Millisecond {
			t.Errorf("Expected wait time around 500ms, got %v", duration)
		}
	})

	// 测试上下文取消
	t.Run("上下文取消", func(t *testing.T) {
		m1 := rs.NewMutex("test_lock_wait_cancel")
		m2 := rs.NewMutex("test_lock_wait_cancel")

		// m1 先获取锁且不释放
		err := m1.Lock()
		if err != nil {
			t.Errorf("m1 Lock failed: %v", err)
		}
		defer m1.Unlock() // 确保测试结束后释放锁

		// 创建可取消的上下文
		ctx, cancel := context.WithCancel(context.Background())

		// 启动一个 goroutine，1秒后取消上下文
		go func() {
			time.Sleep(1 * time.Second)
			cancel()
		}()

		start := time.Now()
		err = m2.LockWait(ctx)
		duration := time.Since(start)

		if err == nil {
			t.Error("Expected cancel error, but got nil")
		}

		if err != context.Canceled {
			t.Errorf("Expected context.Canceled, got %v", err)
		}

		// 应该等待了大约 1 秒
		if duration < 900*time.Millisecond || duration > 1100*time.Millisecond {
			t.Errorf("Expected wait time around 1s, got %v", duration)
		}
	})
}

// BenchmarkRedisMutexLockWait 测量无竞争时的阻塞加锁和释放。
func BenchmarkRedisMutexLockWait(b *testing.B) {
	rdb := testRedis(b)
	rs := NewRedisSync(rdb)
	b.ResetTimer()

	// 测试无竞争情况下的 LockWait 性能
	b.Run("无竞争", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			m := rs.NewMutex(fmt.Sprintf("test_benchmark_lockwait_%d", i))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)

			err := m.LockWait(ctx)
			if err != nil {
				b.Errorf("LockWait: %s", err)
			}
			err = m.Unlock()
			if err != nil {
				b.Errorf("Unlock: %s", err)
			}
			cancel()
		}
	})
}
