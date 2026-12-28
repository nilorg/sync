package sync

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/go-redis/redis/v8"
)

// RedisSync ...
type RedisSync struct {
	Opts  *Options
	Redis *redis.Client
}

// NewRedisSync ...
func NewRedisSync(redis *redis.Client, opts ...Option) *RedisSync {
	return &RedisSync{
		Redis: redis,
		Opts:  newOptions(opts...),
	}
}

// NewMutex 创建互斥锁，返回值同时实现 LeaseMutexer。
func (r *RedisSync) NewMutex(key string, opts ...Option) WaitableMutexer {
	optx := *r.Opts
	for _, o := range opts {
		o(&optx)
	}
	if optx.WaitRetry <= 0 || optx.WaitRetry >= optx.LockTimeout {
		optx.WaitRetry = optx.LockTimeout / 3
	}
	rm := &redisMutex{
		opts:  &optx,
		redis: r.Redis,
		key:   key,
	}
	return rm
}

// redisMutex redis互斥锁
type redisMutex struct {
	opts  *Options
	redis *redis.Client
	key   string

	mu     sync.Mutex
	owner  string
	cancel context.CancelFunc
	done   chan struct{}
}

var _ LeaseMutexer = (*redisMutex)(nil)

var closedLease = func() <-chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}()

// Done 返回本次租期的通知通道，调用方应在加锁成功后保存它。
func (rm *redisMutex) Done() <-chan struct{} {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if rm.done == nil {
		return closedLease
	}
	return rm.done
}

// Lock 尝试加锁一次。
func (rm *redisMutex) Lock() error {
	return rm.lock(context.Background())
}

// lock 每次加锁使用独立标识。等待上下文只控制获取锁，不控制持锁时间。
func (rm *redisMutex) lock(ctx context.Context) error {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if rm.cancel != nil {
		return ErrLockFailed
	}
	if rm.opts.LockTimeout < time.Millisecond {
		return errors.New("sync: LockTimeout must be at least 1ms")
	}
	owner := sessionID()
	// 从发出请求时起保守计算有效期，避免把响应延迟算进可用租期。
	deadline := time.Now().Add(rm.opts.LockTimeout)
	ok, err := rm.redis.SetNX(ctx, rm.lockName(), owner, rm.opts.LockTimeout).Result()
	if err != nil {
		return err
	}
	if !ok || !time.Now().Before(deadline) {
		return ErrLockFailed
	}

	renewCtx, cancel := context.WithCancel(context.Background())
	rm.owner, rm.cancel, rm.done = owner, cancel, make(chan struct{})
	go rm.renew(renewCtx, owner, rm.done, deadline)
	return nil
}

const (
	luaRenew   = `if redis.call("get", KEYS[1]) == ARGV[1] then return redis.call("pexpire", KEYS[1], ARGV[2]) else return 0 end`
	luaRelease = `if redis.call("get", KEYS[1]) == ARGV[1] then return redis.call("del", KEYS[1]) else return 0 end`
)

// renew 按 WaitRetry 调度，每次原子校验持有者并恢复完整租期。
func (rm *redisMutex) renew(ctx context.Context, owner string, done chan struct{}, deadline time.Time) {
	defer close(done)
	ticker := time.NewTicker(rm.opts.WaitRetry)
	defer ticker.Stop()
	keys := []string{rm.lockName()}
	ttl := rm.opts.LockTimeout
	expiry := time.NewTimer(time.Until(deadline))
	defer expiry.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-expiry.C:
			return
		case <-ticker.C:
			start := time.Now()
			if !start.Before(deadline) {
				return
			}
			attempt, cancel := context.WithDeadline(ctx, deadline)
			ok, err := rm.redis.Eval(attempt, luaRenew, keys, owner, ttl.Milliseconds()).Bool()
			cancel()
			if err != nil {
				// 短暂故障可在原租期内重试；不会重新创建已经过期的锁。
				continue
			}
			// 超过上一轮的确认期限后，即使收到迟到的成功响应也不再继续持锁。
			if !ok || !time.Now().Before(deadline) || !expiry.Stop() {
				return
			}
			deadline = start.Add(ttl)
			expiry.Reset(time.Until(deadline))
		}
	}
}

// Unlock 先停止并等待本次续期退出，即使 Redis 释放失败也不留下后台任务。
func (rm *redisMutex) Unlock() error {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if rm.cancel == nil {
		return ErrUnlockFailed
	}
	rm.cancel()
	<-rm.done
	owner := rm.owner
	rm.owner, rm.cancel, rm.done = "", nil, nil
	ok, err := rm.redis.Eval(context.Background(), luaRelease, []string{rm.lockName()}, owner).Bool()
	if err != nil {
		return err
	}
	if !ok {
		return ErrUnlockFailed
	}
	return nil
}

// lockName 返回包含前缀的 Redis 键。
func (rm *redisMutex) lockName() string {
	return rm.opts.KeyPrefix + rm.key
}

// LockWait 等待加锁成功，会一直重试直到加锁成功或者上下文被取消
func (rm *redisMutex) LockWait(ctx context.Context) (err error) {
	for {
		// 尝试加锁
		err = rm.lock(ctx)
		if err == nil {
			// 加锁成功
			return nil
		}

		// 如果不是加锁失败错误，直接返回
		if err != ErrLockFailed {
			return err
		}

		// 加锁失败，等待一段时间后重试，同时监听上下文取消
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(rm.opts.RetryInterval):
			// 继续重试
		}
	}
}
