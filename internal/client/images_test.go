package client

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	orchv1alpha1 "github.com/TorstenDittmann/orch/gen/orch/v1alpha1"
	"github.com/TorstenDittmann/orch/gen/orch/v1alpha1/orchv1alpha1connect"
)

// stuckUploads takes the first message of an upload and then stops reading,
// like a controller waiting for another upload to finish.
type stuckUploads struct {
	orchv1alpha1connect.UnimplementedControlServiceHandler
}

func (stuckUploads) UploadImage(ctx context.Context, stream *connect.ClientStream[orchv1alpha1.UploadImageRequest]) (*connect.Response[orchv1alpha1.UploadImageResponse], error) {
	stream.Receive()
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestUploadImageGivesUpWhenTheControllerStopsReading(t *testing.T) {
	previous := uploadStallTimeout
	uploadStallTimeout = 200 * time.Millisecond
	t.Cleanup(func() { uploadStallTimeout = previous })

	server := httptest.NewUnstartedServer(nil)
	_, handler := orchv1alpha1connect.NewControlServiceHandler(stuckUploads{})
	server.Config.Handler = handler
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	client := &Client{uploads: orchv1alpha1connect.NewControlServiceClient(server.Client(), server.URL)}

	// Far more than the controller's receive window, so sending blocks.
	archive := bytes.NewReader(make([]byte, 64<<20))
	done := make(chan error, 1)
	go func() {
		_, err := client.UploadImage(context.Background(), "myapp:latest", "sha256:abc", archive)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrUploadStalled) {
			t.Fatalf("UploadImage() error = %v, want ErrUploadStalled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("UploadImage() still waits on a controller that stopped reading")
	}
}
