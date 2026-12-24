package control

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"connectrpc.com/connect"
	"github.com/TorstenDittmann/orch/internal/model"
	"github.com/TorstenDittmann/orch/internal/store"
)

const (
	// previewIdleLifetime is how long a pull request preview may go without
	// a deploy before the controller removes it. The action removes a
	// preview when its pull request closes; this catches the runs that
	// never happened or failed.
	previewIdleLifetime = 14 * 24 * time.Hour
	previewReapInterval = time.Hour
	// maxPreviewsPerApplication bounds how many previews of one application
	// a deployer may have at once, so open pull requests can't use up the
	// cluster's application limit or its capacity.
	maxPreviewsPerApplication = 10
)

func (s *service) runPreviewReaper(ctx context.Context) {
	ticker := time.NewTicker(previewReapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.reapStalePreviews(ctx); err != nil && ctx.Err() == nil {
				log.Printf("controller: remove stale previews: %v", err)
			}
		}
	}
}

// reapStalePreviews removes pull request previews whose last deploy is
// older than previewIdleLifetime. Only applications that a pull request run
// of the same number deployed count as previews, so an application that
// merely has a name like hello-pr-3 is left alone.
func (s *service) reapStalePreviews(ctx context.Context) ([]string, error) {
	applications, err := s.state.Applications(ctx, false)
	if err != nil {
		return nil, fmt.Errorf("list applications: %w", err)
	}
	now := s.now().UTC()
	var removed []string
	for _, application := range applications {
		_, number, preview := model.PreviewBase(application.Name)
		if !preview || application.DeletedAt != nil {
			continue
		}
		deployment, err := s.state.Deployment(ctx, application.Name, application.RevisionID)
		if err != nil {
			continue
		}
		if deployment.Source == nil || deployment.Source.Ref != fmt.Sprintf("%d/merge", number) || now.Sub(deployment.CreatedAt) < previewIdleLifetime {
			continue
		}
		key, err := newOpaqueID("previewreap_", s.random)
		if err != nil {
			return removed, err
		}
		if _, err := s.state.RemoveApplication(ctx, application.Name, key, now); err != nil && !errors.Is(err, store.ErrApplicationNotFound) {
			return removed, fmt.Errorf("remove %s: %w", application.Name, err)
		}
		log.Printf("controller: removed preview %s, last deployed %s", application.Name, deployment.CreatedAt.Format(time.RFC3339))
		removed = append(removed, application.Name)
	}
	if len(removed) != 0 && s.reconciler != nil {
		if err := s.reconciler.Reconcile(ctx); err != nil {
			return removed, fmt.Errorf("publish preview removal: %w", err)
		}
	}
	return removed, nil
}

// requirePreviewRoom refuses a new preview of base once it has
// maxPreviewsPerApplication others. Redeploying an existing preview is
// always allowed.
func (s *service) requirePreviewRoom(ctx context.Context, name, base string) error {
	applications, err := s.state.Applications(ctx, false)
	if err != nil {
		return connect.NewError(connect.CodeInternal, errors.New("read applications"))
	}
	others := 0
	for _, application := range applications {
		if application.DeletedAt != nil {
			continue
		}
		if application.Name == name {
			return nil
		}
		if other, _, preview := model.PreviewBase(application.Name); preview && other == base {
			others++
		}
	}
	if others >= maxPreviewsPerApplication {
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("%s already has %d previews; close old pull requests or remove their previews with orch app remove", base, others))
	}
	return nil
}
