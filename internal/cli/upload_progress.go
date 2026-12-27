package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	orchv1alpha1 "github.com/TorstenDittmann/orch/gen/orch/v1alpha1"
	"github.com/TorstenDittmann/orch/internal/client"
)

// uploadArchive uploads the archive open returns and reports progress in
// tenths of size. An upload the controller stopped accepting is tried once
// more from the start, since the controller keeps nothing of it.
func uploadArchive(ctx context.Context, remote imageUploader, image, localID string, size int64, open func() (io.ReadCloser, error), progress io.Writer) (*orchv1alpha1.UploadImageResponse, error) {
	for attempt := 1; ; attempt++ {
		archive, err := open()
		if err != nil {
			return nil, err
		}
		reader := &progressReader{reader: archive, size: size, progress: progress}
		uploaded, err := remote.UploadImage(ctx, image, localID, reader)
		_ = archive.Close()
		if err == nil {
			return uploaded, nil
		}
		if attempt > 1 || !errors.Is(err, client.ErrUploadStalled) || ctx.Err() != nil {
			return nil, err
		}
		fmt.Fprintf(progress, "Upload stalled (%v); trying once more\n", err)
	}
}

// progressReader prints how much of an upload was read at every tenth of
// its expected size, so a long upload shows that it is moving.
type progressReader struct {
	reader   io.Reader
	size     int64
	read     int64
	reported int64
	progress io.Writer
}

func (r *progressReader) Read(buffer []byte) (int, error) {
	n, err := r.reader.Read(buffer)
	r.read += int64(n)
	if r.size > 0 {
		// Tenths, capped below ten: the expected size of a local image is
		// not exact, and the deploy reports when the upload is done.
		tenth := min(r.read*10/r.size, 9)
		if tenth > r.reported {
			r.reported = tenth
			fmt.Fprintf(r.progress, "  uploaded %s of %s\n", formatImageSize(r.read), formatImageSize(r.size))
		}
	}
	return n, err
}
