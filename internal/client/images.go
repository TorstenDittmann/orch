package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"connectrpc.com/connect"
	orchv1alpha1 "github.com/TorstenDittmann/orch/gen/orch/v1alpha1"
)

// uploadChunkBytes stays below the controller's per-message limit.
const uploadChunkBytes = 512 << 10

// uploadStallTimeout ends an upload the controller accepted no data for.
// A busy or stuck controller stops reading, and without a limit the upload
// waits until the CI job is killed.
var uploadStallTimeout = 2 * time.Minute

// uploadResponseTimeout is how long the controller may take to answer once
// the whole archive was sent.
var uploadResponseTimeout = 10 * time.Minute

// ErrUploadStalled reports an upload the controller stopped accepting.
var ErrUploadStalled = errors.New("the controller stopped accepting the upload")

// uploadWatchdog cancels an upload when its deadline passes without being
// moved forward.
type uploadWatchdog struct {
	mu      sync.Mutex
	timer   *time.Timer
	stalled bool
	limit   time.Duration
}

func newUploadWatchdog(limit time.Duration, cancel context.CancelFunc) *uploadWatchdog {
	w := &uploadWatchdog{limit: limit}
	w.timer = time.AfterFunc(limit, func() {
		w.mu.Lock()
		w.stalled = true
		w.mu.Unlock()
		cancel()
	})
	return w
}

// extend gives the upload limit more time from now.
func (w *uploadWatchdog) extend(limit time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.stalled {
		w.limit = limit
		w.timer.Reset(limit)
	}
}

func (w *uploadWatchdog) stop() { w.timer.Stop() }

// err returns ErrUploadStalled with the limit that ran out, or nil.
func (w *uploadWatchdog) err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.stalled {
		return nil
	}
	return fmt.Errorf("%w: no progress for %s", ErrUploadStalled, w.limit)
}

// LookupImage asks whether a local image needs an upload. An empty image
// skips the registry check.
func (client *Client) LookupImage(ctx context.Context, image, localID string) (*orchv1alpha1.LookupImageResponse, error) {
	response, err := client.service.LookupImage(ctx, connect.NewRequest(&orchv1alpha1.LookupImageRequest{Image: image, LocalId: localID}))
	if err != nil {
		return nil, err
	}
	return response.Msg, nil
}

// UploadImage streams an image archive written by docker image save to the
// controller and returns the digest it stored the image as.
func (client *Client) UploadImage(ctx context.Context, image, localID string, archive io.Reader) (*orchv1alpha1.UploadImageResponse, error) {
	uploads := client.uploads
	if uploads == nil {
		uploads = client.service
	}
	// Cancelling, rather than closing, the stream on a read error keeps the
	// controller from storing a truncated archive.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	watchdog := newUploadWatchdog(uploadStallTimeout, cancel)
	defer watchdog.stop()
	stream := uploads.UploadImage(ctx)
	buffer := make([]byte, uploadChunkBytes)
	message := &orchv1alpha1.UploadImageRequest{Image: image, LocalId: localID}
	for {
		n, readErr := io.ReadFull(archive, buffer)
		if n > 0 || message.GetImage() != "" {
			message.Data = buffer[:n]
			if err := stream.Send(message); err != nil {
				// The controller's reason arrives with the response.
				if errors.Is(err, io.EOF) {
					break
				}
				if stalled := watchdog.err(); stalled != nil {
					return nil, stalled
				}
				return nil, err
			}
			watchdog.extend(uploadStallTimeout)
			message = &orchv1alpha1.UploadImageRequest{}
		}
		if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
			break
		}
		if readErr != nil {
			cancel()
			_, _ = stream.CloseAndReceive()
			return nil, readErr
		}
	}
	watchdog.extend(uploadResponseTimeout)
	response, err := stream.CloseAndReceive()
	if err != nil {
		if stalled := watchdog.err(); stalled != nil {
			return nil, stalled
		}
		return nil, err
	}
	return response.Msg, nil
}
