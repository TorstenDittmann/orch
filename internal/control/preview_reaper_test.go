package control

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/TorstenDittmann/orch/internal/config"
	"github.com/TorstenDittmann/orch/internal/model"
)

func TestStalePreviewsAreRemovedAndPreviewsAreCapped(t *testing.T) {
	state, cluster := reconcilerStore(t)
	ctx := context.Background()
	now := reconcilerTestTime.Add(30 * 24 * time.Hour)
	s := newService(state, cluster, nil, nil, nil, nil, func() time.Time { return now })
	deploy := func(name string, at time.Time, ref string) {
		t.Helper()
		manifest := newTestManifest(name, map[string]config.Service{
			"web": {Image: "example/web@sha256:1111111111111111111111111111111111111111111111111111111111111111"},
		})
		canonical := mustCanonicalConfig(t, manifest)
		var source *model.DeploymentSource
		if ref != "" {
			source = &model.DeploymentSource{Repository: "acme/hello", Ref: ref}
		}
		if _, err := state.ApplyApplication(ctx, model.ApplyApplication{
			Name: name, RevisionID: "revision-" + name + at.Format("150405.000000000"), Digest: config.DigestCanonicalJSON(canonical),
			CanonicalManifest: canonical, IdempotencyKey: "key-" + name + "-" + fmt.Sprint(at.UnixNano()), CreatedAt: at, Source: source,
		}); err != nil {
			t.Fatal(err)
		}
	}
	old := now.Add(-previewIdleLifetime - time.Hour)
	deploy("hello", old, "main")
	deploy("hello-pr-1", old, "1/merge")                    // stale preview
	deploy("hello-pr-2", now.Add(-24*time.Hour), "2/merge") // recent preview
	deploy("hello-pr-3", old, "")                           // a name like a preview, deployed by hand
	deploy("hello-pr-4", old, "7/merge")                    // deployed by another pull request's run
	removed, err := s.reapStalePreviews(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(removed, []string{"hello-pr-1"}) {
		t.Fatalf("removed = %v, want only hello-pr-1", removed)
	}
	if application, err := state.Application(ctx, "hello-pr-1"); err == nil && application.DeletedAt == nil {
		t.Fatal("hello-pr-1 is still deployed")
	}

	// hello-pr-2, -3 and -4 remain; seven more fill the cap.
	for number := 10; number < 17; number++ {
		deploy(fmt.Sprintf("hello-pr-%d", number), now, fmt.Sprintf("%d/merge", number))
	}
	if err := s.requirePreviewRoom(ctx, "hello-pr-99", "hello"); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("new preview past the cap = %v", err)
	}
	if err := s.requirePreviewRoom(ctx, "hello-pr-10", "hello"); err != nil {
		t.Fatalf("redeploying an existing preview = %v", err)
	}
	if err := s.requirePreviewRoom(ctx, "other-pr-1", "other"); err != nil {
		t.Fatalf("another application's preview = %v", err)
	}
}
