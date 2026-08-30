package captcha

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAcquireBrowserLockBusyReturnsSentinel(t *testing.T) {
	if err := acquireBrowserLock(context.Background()); err != nil {
		t.Fatalf("acquire free lock: %v", err)
	}

	// 锁被占用时，等待方应在 ctx 到期后拿到哨兵错误，且底层 ctx 错误可被 errors.Is 识别。
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := acquireBrowserLock(ctx)
	if !errors.Is(err, ErrBrowserBusy) {
		t.Fatalf("busy acquire error = %v, want ErrBrowserBusy in chain", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("busy acquire error = %v, want context.DeadlineExceeded in chain", err)
	}

	releaseBrowserLock()

	// 释放后应能立即再次取锁（跨 goroutine 释放由 channel 语义保证）。
	if err := acquireBrowserLock(context.Background()); err != nil {
		t.Fatalf("re-acquire after release: %v", err)
	}
	releaseBrowserLock()

	// ctx 已死时即使锁空闲也不该开始新的浏览器操作。
	dead, deadCancel := context.WithCancel(context.Background())
	deadCancel()
	err = acquireBrowserLock(dead)
	if !errors.Is(err, ErrBrowserBusy) || !errors.Is(err, context.Canceled) {
		t.Fatalf("dead-ctx acquire error = %v, want ErrBrowserBusy + context.Canceled", err)
	}
}

func TestReleaseBrowserLockWithoutHoldPanics(t *testing.T) {
	// 与 sync.Mutex.Unlock 一致：未持锁的释放属编程错误，必须 panic 暴露。
	defer func() {
		if recover() == nil {
			t.Fatal("releaseBrowserLock without holding the lock should panic")
		}
	}()
	releaseBrowserLock()
}

func TestOpenWindowsChromeRequestSessionBusyReturnsSentinel(t *testing.T) {
	held, err := OpenWindowsChromeRequestSession(context.Background(), BootstrapRequest{})
	if err != nil {
		t.Fatalf("open session on free lock: %v", err)
	}
	// 直接归还租约，绕开会话 Close 的桥接脚本调用；本用例只关心锁语义。
	defer releaseBrowserLock()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	session, err := OpenWindowsChromeRequestSession(ctx, BootstrapRequest{})
	if session != nil {
		t.Fatalf("busy open should not return a session, got %v", session)
	}
	if !errors.Is(err, ErrBrowserBusy) {
		t.Fatalf("busy open error = %v, want ErrBrowserBusy in chain", err)
	}
	_ = held
}
