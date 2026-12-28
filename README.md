# sync

distributed  sync lock

分布式同步锁（支持 Redis 实现）

## 特性
- 支持分布式互斥锁
- 支持阻塞等待加锁（LockWait）
- 支持自定义锁超时、重试间隔
- 支持通过可选接口 `LeaseMutexer` 监听本次租期结束

## 安装
```shell
go get github.com/nilorg/sync
```

## 快速开始
```go
import (
    "context"
    "time"
    "github.com/go-redis/redis/v8"
    "github.com/nilorg/sync"
)

func main() {
    rdb := redis.NewClient(&redis.Options{
        Addr: "localhost:6379",
    })
    rs := sync.NewRedisSync(rdb)
    m := rs.NewMutex("my_key")
    // 普通加锁
    if err := m.Lock(); err != nil {
        return
    }
    // 解锁
    if err := m.Unlock(); err != nil {
        return // 记录异常并核对业务结果
    }

    // 阻塞等待加锁
    ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
    defer cancel()
    if err := m.LockWait(ctx); err != nil {
        return
    }
    if err := m.Unlock(); err != nil {
        return // 记录异常并核对业务结果
    }
}
```

## 租期与续期

- `LockTimeout` 是首次加锁和每次续期的有效期，默认 20 秒，最小 1 毫秒。
- `WaitRetry` 是自动续期间隔，默认 6 秒。若非正或不小于租期，使用租期的三分之一。请给网络延迟和调度抖动留出余量。
- `RetryInterval` 是 `LockWait` 竞争失败后的重试间隔，默认 100 毫秒。传入的上下文仅控制获取锁，成功后取消上下文不会主动释放锁。

每次成功加锁后应调用一次 `Unlock`，即使业务执行失败也要释放。续期和释放通过 Lua 原子校验持有者，需要 Redis 允许 `EVAL`、`GET`、`PEXPIRE` 和 `DEL`。解锁失败也会停止续期。

网络中断或进程长时间暂停可能导致租期届满。Redis 实现从发送加锁或续期请求时起保守计算有效期。如果加锁成功的响应到达时已超过租期，`Lock` 返回 `ErrLockFailed`。续期遇到临时错误会在已确认的租期内重试。

## 监听租期结束

`NewMutex` 仍返回 `WaitableMutexer`。需要通知的调用方可在加锁前断言 `LeaseMutexer`，并在每次成功加锁后保存一次 `Done()` 返回的通道。以下示例在租期结束时取消业务上下文：

```go
func run(ctx context.Context, m sync.WaitableMutexer, work func(context.Context) error) (err error) {
    lease, ok := m.(sync.LeaseMutexer)
    if !ok {
        return errors.New("锁实现不支持租期通知")
    }
    if err = lease.LockWait(ctx); err != nil {
        return err
    }
    defer func() {
        if unlockErr := lease.Unlock(); err == nil {
            err = unlockErr
        }
    }()
    done := lease.Done()
    task, cancel := context.WithCancel(ctx)
    defer cancel()
    go func() {
        select {
        case <-done:
            cancel()
        case <-task.Done():
        }
    }()
    if err = work(task); err != nil {
        return err
    }
    return task.Err()
}
```

示例需额外导入标准库 `errors`。未持锁时 `Done()` 返回已关闭的通道。主动解锁、续期发现锁被删除或持有者改变、到期仍未确认续期，都会关闭本次通道。再次加锁后会得到新通道。收到通知后仍需调用一次 `Unlock` 清理本次持锁状态。

通知依赖续期检查和本地调度，无法撤回已经发出的请求。业务应响应上下文取消，并在目标系统使用版本校验或幂等机制保护关键写入。

## 接口说明

### Mutexer
```
type Mutexer interface {
    Lock() error
    Unlock() error
}
```

### WaitableMutexer
```
type WaitableMutexer interface {
    Mutexer
    LockWait(ctx context.Context) error // 阻塞直到加锁成功或上下文取消
}
```

### LeaseMutexer
```go
type LeaseMutexer interface {
    WaitableMutexer
    Done() <-chan struct{}
}
```

## 测试

Redis 集成测试和基准测试使用独立的 Unix 套接字，关闭 TCP 和持久化。需要本机安装 `redis-server`，缺少时会跳过这些测试。

```shell
go test -race -v ./...
```

## License
MIT
