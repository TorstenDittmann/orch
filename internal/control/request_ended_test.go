package control

import (
	"context"
	"crypto/x509"
	"testing"
	"time"

	"connectrpc.com/connect"
	orchv1alpha1 "github.com/TorstenDittmann/orch/gen/orch/v1alpha1"
)

func TestGetApplicationReportsAnExpiredRequestAsDeadlineExceeded(t *testing.T) {
	state, cluster := reconcilerStore(t)
	s := newService(state, cluster, nil, nil, nil, nil, func() time.Time { return reconcilerTestTime })
	admin := context.WithValue(context.Background(), principalKey{}, authenticatedPrincipal{certificate: &x509.Certificate{}})
	expired, cancel := context.WithDeadline(admin, time.Now().Add(-time.Second))
	defer cancel()
	if _, err := s.GetApplication(expired, connect.NewRequest(&orchv1alpha1.GetApplicationRequest{Name: "hello"})); connect.CodeOf(err) != connect.CodeDeadlineExceeded {
		t.Fatalf("expired request = %v, want deadline_exceeded", err)
	}
	canceled, stop := context.WithCancel(admin)
	stop()
	if _, err := s.GetApplication(canceled, connect.NewRequest(&orchv1alpha1.GetApplicationRequest{Name: "hello"})); connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("canceled request = %v, want canceled", err)
	}
}
