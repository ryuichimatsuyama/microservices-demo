package main

import (
	"context"
	"net"
	"time"

	"google.golang.org/grpc"
)

// 2つの合計は、Podの terminationGracePeriodSeconds より短くする
const (
	// 停止の合図の後も、送り先の一覧から外れるまでは新しい注文を受け付ける
	drainDelay = 5 * time.Second
	// 処理中の注文を待つ上限。Istioの注文の制限時間(8秒)より長くする
	drainTimeout = 10 * time.Second
)

// serveUntilStopped serves requests until ctx is done, then keeps accepting
// them for delay and waits up to timeout for the ones still in progress.
func serveUntilStopped(ctx context.Context, srv *grpc.Server, lis net.Listener, delay, timeout time.Duration) error {
	served := make(chan error, 1)
	go func() { served <- srv.Serve(lis) }()

	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down: waiting for orders in progress")
	time.Sleep(delay)

	force := time.AfterFunc(timeout, func() {
		log.Warn("shutting down: orders are still in progress")
		srv.Stop()
	})
	defer force.Stop()
	srv.GracefulStop()
	return <-served
}
