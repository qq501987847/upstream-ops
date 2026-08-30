package captcha

import (
	"context"
	"errors"
	"fmt"
)

// ErrBrowserBusy 等待全局浏览器锁期间 ctx 到期时返回的哨兵错误。
// 它表示本次调用从未真正拿到浏览器（排队即超时），调用方（如 monitor 扫描）
// 可据此按「跳过」处理，而不是当作渠道故障误报。
// 返回的错误同时用 %w 链上底层 ctx 错误，errors.Is 对两者都成立。
var ErrBrowserBusy = errors.New("浏览器正忙：等待全局浏览器空闲超时")

// browserLock 全局浏览器互斥锁：桌面环境无法同时运行多个受控 Chromium，
// 所有浏览器操作（cf_bootstrap、Windows Chrome 桥接、请求会话租约）必须先取锁。
// 用容量为 1 的 channel 而不是 sync.Mutex 实现，原因有二：
//  1. 等待可被 ctx 取消——并行扫描时排队的调用不再干等到超时才报 ctx 错误；
//  2. 释放不要求与获取在同一 goroutine——会话租约（Open→Close）跨调用链持锁。
var browserLock = make(chan struct{}, 1)

// acquireBrowserLock 取得全局浏览器锁；等待期间 ctx 到期则返回 ErrBrowserBusy。
// 成功后必须调用 releaseBrowserLock 释放（通常 defer，panic 时同样生效）。
func acquireBrowserLock(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// ctx 已死时绝不开始新的浏览器操作；select 双 case 就绪时的随机选择
	// 会让「过期 ctx + 空闲锁」偶尔拿到锁，这里先行短路保证确定性。
	select {
	case <-ctx.Done():
		return fmt.Errorf("%w（%w）", ErrBrowserBusy, ctx.Err())
	default:
	}
	select {
	case browserLock <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w（%w）", ErrBrowserBusy, ctx.Err())
	}
}

// releaseBrowserLock 释放全局浏览器锁。与 sync.Mutex.Unlock 语义一致：
// 未持锁时调用属编程错误，直接 panic 暴露而不是静默吞掉。
func releaseBrowserLock() {
	select {
	case <-browserLock:
	default:
		panic("captcha: releaseBrowserLock 在未持有浏览器锁时被调用")
	}
}
