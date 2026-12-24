package control

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	orchv1alpha1 "github.com/TorstenDittmann/orch/gen/orch/v1alpha1"
	"github.com/TorstenDittmann/orch/gen/orch/v1alpha1/orchv1alpha1connect"
	controlclient "github.com/TorstenDittmann/orch/internal/client"
	clusterctl "github.com/TorstenDittmann/orch/internal/cluster"
	"github.com/TorstenDittmann/orch/internal/config"
	"github.com/TorstenDittmann/orch/internal/security"
)

func TestAccessTokensGiveLimitedAccessToOneApplication(t *testing.T) {
	_, dataDir, contextPath, _ := bootstrapController(t)
	server, err := Start(context.Background(), Options{DataDir: dataDir, Listen: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Shutdown(context.Background()) })
	endpoint := "https://" + server.Addr().String()
	rewriteContextServer(t, contextPath, endpoint)
	credentials, err := clusterctl.LoadAdministratorCredentials(contextPath, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	admin, err := controlclient.New(contextPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.CloseIdleConnections)
	ctx := context.Background()

	deployToken, err := admin.CreateAccessToken(ctx, "hello", "hello", false, time.Hour)
	if err != nil || deployToken.GetToken().GetReadOnly() || !strings.HasPrefix(deployToken.GetValue(), "orch_") {
		t.Fatalf("CreateAccessToken() = %+v, %v", deployToken, err)
	}
	viewToken, err := admin.CreateAccessToken(ctx, "hello-read-only", "hello", true, time.Hour)
	if err != nil || !viewToken.GetToken().GetReadOnly() {
		t.Fatalf("CreateAccessToken(read-only) = %+v, %v", viewToken, err)
	}
	if _, err := admin.CreateAccessToken(ctx, "hello", "hello", false, time.Hour); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("duplicate name = %v", err)
	}
	if _, err := admin.CreateAccessToken(ctx, "long", "hello", false, 400*24*time.Hour); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("too long a lifetime = %v", err)
	}
	listed, err := admin.ListAccessTokens(ctx)
	if err != nil || len(listed) != 2 || listed[0].GetName() != "hello" || listed[0].GetLastUsedAt() != nil {
		t.Fatalf("ListAccessTokens() = %+v, %v", listed, err)
	}

	exchange := orchv1alpha1connect.NewCredentialServiceClient(tlsHTTPClient(credentials.RootCAs, tls.Certificate{}), endpoint)
	connectWith := func(value string) (orchv1alpha1connect.ControlServiceClient, error) {
		_, credential, err := security.ParseAccessToken(value)
		if err != nil {
			t.Fatal(err)
		}
		csr, key, err := security.GenerateDeployerCertificateRequest(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		response, err := exchange.ExchangeAccessToken(ctx, connect.NewRequest(&orchv1alpha1.ExchangeAccessTokenRequest{Token: credential, CertificateRequestDer: csr}))
		if err != nil {
			return nil, err
		}
		pair, err := tls.X509KeyPair(response.Msg.GetCertificatePem(), key)
		if err != nil {
			t.Fatal(err)
		}
		return generatedClient(tlsHTTPClient(credentials.RootCAs, pair), endpoint), nil
	}
	if _, err := exchange.ExchangeAccessToken(ctx, connect.NewRequest(&orchv1alpha1.ExchangeAccessTokenRequest{
		Token: "0123456789abcdef." + strings.Repeat("A", 43), CertificateRequestDer: []byte{1},
	})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unknown token = %v", err)
	}

	deployer, err := connectWith(deployToken.GetValue())
	if err != nil {
		t.Fatal(err)
	}
	hello := mustCanonicalConfig(t, newTestManifest("hello", map[string]config.Service{
		"web": {Image: "example/web@sha256:1111111111111111111111111111111111111111111111111111111111111111"},
	}))
	if _, err := deployer.ApplyApplication(ctx, connect.NewRequest(&orchv1alpha1.ApplyApplicationRequest{CanonicalManifestJson: hello, IdempotencyKey: "token-hello-key-0001"})); err != nil {
		t.Fatalf("deploy with token = %v", err)
	}
	other := mustCanonicalConfig(t, newTestManifest("other", map[string]config.Service{
		"web": {Image: "example/web@sha256:1111111111111111111111111111111111111111111111111111111111111111"},
	}))
	if _, err := deployer.ApplyApplication(ctx, connect.NewRequest(&orchv1alpha1.ApplyApplicationRequest{CanonicalManifestJson: other, IdempotencyKey: "token-other-key-0001"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("deploy another application = %v", err)
	}
	privileged := mustCanonicalConfig(t, newTestManifest("hello", map[string]config.Service{
		"docker": {Image: "example/docker@sha256:1111111111111111111111111111111111111111111111111111111111111111", Privileged: true},
	}))
	if _, err := deployer.ApplyApplication(ctx, connect.NewRequest(&orchv1alpha1.ApplyApplicationRequest{CanonicalManifestJson: privileged, IdempotencyKey: "token-privileged-key-1"})); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "privileged services (docker)") {
		t.Fatalf("deployer deploying a privileged service = %v", err)
	}
	// Only an administrator may open private networks to the application;
	// after that, the deployer may keep deploying with it on.
	privateManifest := newTestManifest("hello", map[string]config.Service{
		"web": {Image: "example/web@sha256:1111111111111111111111111111111111111111111111111111111111111111"},
	})
	privateManifest.AllowPrivateNetwork = true
	private := mustCanonicalConfig(t, privateManifest)
	if _, err := deployer.ApplyApplication(ctx, connect.NewRequest(&orchv1alpha1.ApplyApplicationRequest{CanonicalManifestJson: private, IdempotencyKey: "token-private-key-01"})); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "allowPrivateNetwork") {
		t.Fatalf("deployer turning on allowPrivateNetwork = %v", err)
	}
	if _, err := admin.ApplyApplication(ctx, private, "admin-private-key-01"); err != nil {
		t.Fatalf("administrator turning on allowPrivateNetwork = %v", err)
	}
	privateManifest = newTestManifest("hello", map[string]config.Service{
		"web": {Image: "example/web@sha256:2222222222222222222222222222222222222222222222222222222222222222"},
	})
	privateManifest.AllowPrivateNetwork = true
	if _, err := deployer.ApplyApplication(ctx, connect.NewRequest(&orchv1alpha1.ApplyApplicationRequest{CanonicalManifestJson: mustCanonicalConfig(t, privateManifest), IdempotencyKey: "token-private-key-02"})); err != nil {
		t.Fatalf("deployer keeping allowPrivateNetwork = %v", err)
	}
	capable := mustCanonicalConfig(t, newTestManifest("hello", map[string]config.Service{
		"web": {Image: "example/web@sha256:1111111111111111111111111111111111111111111111111111111111111111", Capabilities: []string{"CAP_SETUID"}},
	}))
	if _, err := deployer.ApplyApplication(ctx, connect.NewRequest(&orchv1alpha1.ApplyApplicationRequest{CanonicalManifestJson: capable, IdempotencyKey: "token-capabilities-key-1"})); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "Linux capabilities (web)") {
		t.Fatalf("deployer granting capabilities = %v", err)
	}
	adminRevision, err := admin.ApplyApplication(ctx, capable, "admin-capabilities-key-1")
	if err != nil {
		t.Fatalf("administrator granting capabilities = %v", err)
	}
	if _, err := deployer.RollbackApplication(ctx, connect.NewRequest(&orchv1alpha1.RollbackApplicationRequest{
		Application: "hello", RevisionId: adminRevision.GetRevisionId(), ExpectedGeneration: adminRevision.GetGeneration(), IdempotencyKey: "token-capability-rollback",
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("deployer rolling back to capabilities = %v", err)
	}
	// A token limited to domains routes only those domains and their
	// subdomains, and never the public listener.
	scopedToken, err := admin.CreateAccessToken(ctx, "hello-scoped", "hello", false, time.Hour, "Example.COM.", "example.com")
	if err != nil || strings.Join(scopedToken.GetToken().GetDomains(), ",") != "example.com" {
		t.Fatalf("CreateAccessToken(domains) = %+v, %v", scopedToken, err)
	}
	if _, err := admin.CreateAccessToken(ctx, "hello-scoped-view", "hello", true, time.Hour, "example.com"); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("read-only token with domains = %v", err)
	}
	if _, err := admin.CreateAccessToken(ctx, "hello-wild", "hello", false, time.Hour, "*.example.com"); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("wildcard domain limit = %v", err)
	}
	scoped, err := connectWith(scopedToken.GetValue())
	if err != nil {
		t.Fatal(err)
	}
	routed := func(http config.HTTP) []byte {
		return mustCanonicalConfig(t, newTestManifest("hello", map[string]config.Service{
			"web": {Image: "example/web@sha256:1111111111111111111111111111111111111111111111111111111111111111", HTTP: &http},
		}))
	}
	if _, err := scoped.ApplyApplication(ctx, connect.NewRequest(&orchv1alpha1.ApplyApplicationRequest{
		CanonicalManifestJson: routed(config.HTTP{Port: 8080, Domains: []string{"app.example.com"}, HealthPath: "/health", HTTPS: true}), IdempotencyKey: "scoped-allowed-key-01",
	})); err != nil {
		t.Fatalf("scoped deploy of a subdomain = %v", err)
	}
	if _, err := scoped.ApplyApplication(ctx, connect.NewRequest(&orchv1alpha1.ApplyApplicationRequest{
		CanonicalManifestJson: routed(config.HTTP{Port: 8080, Domains: []string{"app.example.org"}, HealthPath: "/health", HTTPS: true}), IdempotencyKey: "scoped-other-key-0001",
	})); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "app.example.org") {
		t.Fatalf("scoped deploy of another domain = %v", err)
	}
	if _, err := scoped.ApplyApplication(ctx, connect.NewRequest(&orchv1alpha1.ApplyApplicationRequest{
		CanonicalManifestJson: routed(config.HTTP{Port: 8080, Public: true, HealthPath: "/health"}), IdempotencyKey: "scoped-public-key-001",
	})); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "public listener") {
		t.Fatalf("scoped deploy of the public listener = %v", err)
	}
	// A deployer without domain limits may not add routes on a domain
	// another application routes: a longer path or an exact host under a
	// wildcard would take that application's traffic.
	shop := mustCanonicalConfig(t, newTestManifest("shop", map[string]config.Service{
		"web": {Image: "example/web@sha256:1111111111111111111111111111111111111111111111111111111111111111",
			HTTP: &config.HTTP{Port: 8080, Domains: []string{"*.apps.example.net", "shop.example.net"}, HealthPath: "/health", HTTPS: true}},
	}))
	if _, err := admin.ApplyApplication(ctx, shop, "admin-shop-key-000001"); err != nil {
		t.Fatal(err)
	}
	for name, http := range map[string]config.HTTP{
		"a path on its domain":      {Port: 8080, Domains: []string{"shop.example.net"}, Paths: []string{"/login"}, HealthPath: "/health", HTTPS: true},
		"a name under its wildcard": {Port: 8080, Domains: []string{"hello.apps.example.net"}, HealthPath: "/health", HTTPS: true},
	} {
		if _, err := deployer.ApplyApplication(ctx, connect.NewRequest(&orchv1alpha1.ApplyApplicationRequest{
			CanonicalManifestJson: routed(http), IdempotencyKey: "shared-" + strings.ReplaceAll(name, " ", "-"),
		})); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "routed by application shop") {
			t.Fatalf("deployer taking %s = %v", name, err)
		}
	}
	if _, err := deployer.ApplyApplication(ctx, connect.NewRequest(&orchv1alpha1.ApplyApplicationRequest{
		CanonicalManifestJson: routed(config.HTTP{Port: 8080, Domains: []string{"hello.example.net"}, HealthPath: "/health", HTTPS: true}), IdempotencyKey: "shared-own-domain-0001",
	})); err != nil {
		t.Fatalf("deployer routing a free domain = %v", err)
	}
	// An administrator may share it, and the deployer keeps its domain.
	api := mustCanonicalConfig(t, newTestManifest("api", map[string]config.Service{
		"web": {Image: "example/web@sha256:1111111111111111111111111111111111111111111111111111111111111111",
			HTTP: &config.HTTP{Port: 8080, Domains: []string{"hello.example.net"}, Paths: []string{"/api"}, HealthPath: "/health", HTTPS: true}},
	}))
	if _, err := admin.ApplyApplication(ctx, api, "admin-api-key-0000001"); err != nil {
		t.Fatalf("administrator sharing a domain = %v", err)
	}
	if _, err := deployer.ApplyApplication(ctx, connect.NewRequest(&orchv1alpha1.ApplyApplicationRequest{
		CanonicalManifestJson: routed(config.HTTP{Port: 8081, Domains: []string{"hello.example.net"}, HealthPath: "/health", HTTPS: true}), IdempotencyKey: "shared-own-domain-0002",
	})); err != nil {
		t.Fatalf("deployer keeping its domain after an administrator shared it = %v", err)
	}
	if _, err := deployer.CreateAccessToken(ctx, connect.NewRequest(&orchv1alpha1.CreateAccessTokenRequest{Name: "escalate", Application: "other"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("deployer creating a token = %v", err)
	}

	viewer, err := connectWith(viewToken.GetValue())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := viewer.GetApplication(ctx, connect.NewRequest(&orchv1alpha1.GetApplicationRequest{Name: "hello"})); err != nil {
		t.Fatalf("viewer GetApplication = %v", err)
	}
	if _, err := viewer.ListDeployments(ctx, connect.NewRequest(&orchv1alpha1.ListDeploymentsRequest{Application: "hello", Limit: 5})); err != nil {
		t.Fatalf("viewer ListDeployments = %v", err)
	}
	if _, err := viewer.ApplyApplication(ctx, connect.NewRequest(&orchv1alpha1.ApplyApplicationRequest{CanonicalManifestJson: hello, IdempotencyKey: "viewer-hello-key-0001"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer deploy = %v", err)
	}
	if _, err := viewer.RollbackApplication(ctx, connect.NewRequest(&orchv1alpha1.RollbackApplicationRequest{Application: "hello"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer rollback = %v", err)
	}
	if _, err := viewer.GetApplication(ctx, connect.NewRequest(&orchv1alpha1.GetApplicationRequest{Name: "other"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer reading another application = %v", err)
	}

	if _, err := viewer.ListCronRuns(ctx, connect.NewRequest(&orchv1alpha1.ListCronRunsRequest{Application: "hello", Limit: 5})); err != nil {
		t.Fatalf("viewer ListCronRuns = %v", err)
	}
	if _, err := viewer.ListCronRuns(ctx, connect.NewRequest(&orchv1alpha1.ListCronRunsRequest{Application: "other", Limit: 5})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer cron runs of another application = %v", err)
	}
	tailLogs := func(application string) error {
		stream, err := viewer.TailLogs(ctx, connect.NewRequest(&orchv1alpha1.TailLogsRequest{Application: application, Service: "web", Replica: 1, TailLines: 10}))
		if err != nil {
			return err
		}
		defer stream.Close()
		for stream.Receive() {
		}
		return stream.Err()
	}
	// No agent runs the replica in this test, so reading its logs gets past
	// authorization and then fails for lack of a node.
	if err := tailLogs("hello"); err == nil || connect.CodeOf(err) == connect.CodePermissionDenied {
		t.Fatalf("viewer logs of own application = %v", err)
	}
	if err := tailLogs("other"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer logs of another application = %v", err)
	}
	if _, err := viewer.ListSecrets(ctx, connect.NewRequest(&orchv1alpha1.ListSecretsRequest{Application: "hello"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer ListSecrets = %v", err)
	}

	adminService := generatedClient(tlsHTTPClient(credentials.RootCAs, credentials.Certificate), endpoint)
	if _, err := adminService.CreateAccessToken(ctx, connect.NewRequest(&orchv1alpha1.CreateAccessTokenRequest{Name: "mixed", Application: "hello", Administrator: true})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("administrator token limited to an application = %v", err)
	}
	if _, err := adminService.CreateAccessToken(ctx, connect.NewRequest(&orchv1alpha1.CreateAccessTokenRequest{Name: "mixed", ReadOnly: true, Administrator: true})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("read-only administrator token = %v", err)
	}
	adminToken, err := admin.CreateAdministratorAccessToken(ctx, "panel", time.Hour)
	if err != nil || !adminToken.GetToken().GetAdministrator() || adminToken.GetToken().GetApplication() != "" {
		t.Fatalf("CreateAdministratorAccessToken() = %+v, %v", adminToken, err)
	}
	if _, err := deployer.CreateAccessToken(ctx, connect.NewRequest(&orchv1alpha1.CreateAccessTokenRequest{Name: "escalate", Administrator: true})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("deployer creating an administrator token = %v", err)
	}
	administrator, err := connectWith(adminToken.GetValue())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := administrator.ApplyApplication(ctx, connect.NewRequest(&orchv1alpha1.ApplyApplicationRequest{CanonicalManifestJson: other, IdempotencyKey: "admin-other-key-0001"})); err != nil {
		t.Fatalf("administrator token deploying any application = %v", err)
	}
	if _, err := administrator.ListNodes(ctx, connect.NewRequest(&orchv1alpha1.ListNodesRequest{})); err != nil {
		t.Fatalf("administrator token ListNodes = %v", err)
	}
	if _, err := administrator.ListSecrets(ctx, connect.NewRequest(&orchv1alpha1.ListSecretsRequest{Application: "hello"})); err != nil {
		t.Fatalf("administrator token ListSecrets = %v", err)
	}

	listed, err = admin.ListAccessTokens(ctx)
	if err != nil || listed[0].GetLastUsedAt() == nil {
		t.Fatalf("last use was not recorded: %+v, %v", listed, err)
	}
	if revoked, err := admin.DeleteAccessToken(ctx, "hello"); err != nil || !revoked {
		t.Fatalf("DeleteAccessToken() = %v, %v", revoked, err)
	}
	if _, err := connectWith(deployToken.GetValue()); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("exchange after revoke = %v", err)
	}
}

func TestDomainsOverlap(t *testing.T) {
	for _, test := range []struct {
		a, b string
		want bool
	}{
		{"example.com", "example.com", true},
		{"*.example.com", "shop.example.com", true},
		{"shop.example.com", "*.example.com", true},
		{"*.example.com", "*.example.com", true},
		{"*.example.com", "a.b.example.com", false},
		{"*.example.com", "example.com", false},
		{"*.example.com", "*.shop.example.com", false},
		{"shop.example.com", "example.com", false},
	} {
		if got := domainsOverlap(test.a, test.b); got != test.want {
			t.Errorf("domainsOverlap(%q, %q) = %v, want %v", test.a, test.b, got, test.want)
		}
	}
}
