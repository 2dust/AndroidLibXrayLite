package libv2ray

import (
	"context"
	"errors"
	"io"
	"net/http/httptrace"
	"sync/atomic"
	"time"
)

// AssetDownloadObserver reports whether the caller still owns this download.
// IsActive is called before starting and at each health check until the call returns.
type AssetDownloadObserver interface {
	IsActive() bool
}

var errAssetDownloadStalled = errors.New("asset download made no progress")

// DownloadAssetIfAvailable reports a missing release asset separately so the
// caller can try the previous release. All other failures remain errors.
func (x *CoreController) DownloadAssetIfAvailable(url, outboundTag, headersJSON, filePath string, stallMillis int64, observer AssetDownloadObserver) (bool, error) {
	err := x.DownloadAssetToFile(url, outboundTag, headersJSON, filePath, stallMillis, observer)
	if errors.Is(err, errCoreNotFound) {
		return false, nil
	}
	return err == nil, err
}

// DownloadAssetToFile streams an asset with a progress watchdog and no total
// deadline. Interrupted or incomplete transfers leave the destination intact.
func (x *CoreController) DownloadAssetToFile(url, outboundTag, headersJSON, filePath string, stallMillis int64, observer AssetDownloadObserver) error {
	if observer == nil || !observer.IsActive() {
		return context.Canceled
	}
	stall := time.Duration(stallMillis) * time.Millisecond
	if stall <= 0 {
		stall = 15 * time.Second
	}

	ctx, _, err := x.beginProbe()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	start := time.Now()
	var lastProgress atomic.Int64
	markProgress := func() { lastProgress.Store(time.Since(start).Nanoseconds()) }
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotFirstResponseByte: markProgress})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(min(time.Second, stall/4))
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !observer.IsActive() {
					cancel(context.Canceled)
					return
				}
				if time.Since(start).Nanoseconds()-lastProgress.Load() >= stall.Nanoseconds() {
					cancel(errAssetDownloadStalled)
					return
				}
			}
		}
	}()
	defer func() {
		cancel(nil)
		<-done
	}()

	// Release the core before waiting for a possibly reentrant observer.
	defer x.probes.Done()
	_, err = x.downloadURLToFile(ctx, url, outboundTag, headersJSON, filePath, markProgress)
	if err != nil && context.Cause(ctx) != nil {
		return context.Cause(ctx)
	}
	return err
}

type assetProgressReader struct {
	io.ReadCloser
	progress func()
}

func (r assetProgressReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.progress()
	}
	return n, err
}
