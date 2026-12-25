package sync

import "time"

// Options ...
type Options struct {
	KeyPrefix     string
	LockTimeout   time.Duration
	WaitRetry     time.Duration
	RetryInterval time.Duration
}

// Option 为可选参数赋值的函数
type Option func(*Options)

// newOptions 创建可选参数
func newOptions(opts ...Option) *Options {
	opt := &Options{
		KeyPrefix:     "synclock:",
		LockTimeout:   20 * time.Second,
		WaitRetry:     6 * time.Second,
		RetryInterval: 100 * time.Millisecond,
	}
	for _, o := range opts {
		o(opt)
	}
	return opt
}

// KeyPrefix ...
func KeyPrefix(keyPrefix string) Option {
	return func(o *Options) {
		o.KeyPrefix = keyPrefix
	}
}

// LockTimeout 设置首次加锁和每次续期的有效期，至少 1 毫秒，默认 20 秒。
func LockTimeout(lockTimeout time.Duration) Option {
	return func(o *Options) {
		o.LockTimeout = lockTimeout
	}
}

// WaitRetry 设置续期间隔，默认 6 秒。非正值或不小于租期时改用租期的三分之一。
func WaitRetry(waitRetry time.Duration) Option {
	return func(o *Options) {
		o.WaitRetry = waitRetry
	}
}

// RetryInterval 设置 LockWait 竞争失败后的重试间隔，默认 100 毫秒。
func RetryInterval(retryInterval time.Duration) Option {
	return func(o *Options) {
		o.RetryInterval = retryInterval
	}
}
