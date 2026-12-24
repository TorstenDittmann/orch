package config

import (
	"slices"
	"testing"
)

func TestPreviewRenamesPrefixesDomainsAndDropsProductionOnlySettings(t *testing.T) {
	public, node := 5432, 30000
	manifest := &Manifest{
		Name: "hello",
		Services: map[string]Service{
			"web": {Replicas: 4, Autoscale: &Autoscale{Min: 2, Max: 8, CPUPercent: 70}, HTTP: &HTTP{
				Port: 8080, Public: true, HTTPS: true, HealthPath: "/",
				Domains:     []string{"example.com", "www.example.com", "*.apps.example.com", "api.example.com"},
				Redirects:   map[string]string{"www.example.com": "example.com"},
				DomainPorts: map[string]int{"api.example.com": 9090},
			}},
			"db":  {Replicas: 1, TCP: &TCP{Port: 5432, PublicPort: &public, NodePort: &node}},
			"dns": {Replicas: 2, UDP: &UDP{Port: 53, NodePort: 5353}},
		},
		Volumes:       map[string]Volume{"data": {Driver: "local", Backup: &VolumeBackup{Schedule: "0 3 * * *", Keep: 7}}},
		Notifications: []Notification{{}},
		Deploy:        Deployment{AutoUpdate: true},
	}
	urls, err := Preview(manifest, 12)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"https://pr-12.api.example.com", "https://pr-12.example.com"}; !slices.Equal(urls, want) {
		t.Fatalf("urls = %v, want %v", urls, want)
	}
	if manifest.Name != "hello-pr-12" {
		t.Fatalf("name = %s", manifest.Name)
	}
	web := manifest.Services["web"]
	if web.Replicas != 1 || web.Autoscale != nil || web.HTTP.Public {
		t.Fatalf("web = %+v", web)
	}
	if want := []string{"pr-12.example.com", "pr-12.www.example.com", "*.pr-12.apps.example.com", "pr-12.api.example.com"}; !slices.Equal(web.HTTP.Domains, want) {
		t.Fatalf("domains = %v", web.HTTP.Domains)
	}
	if web.HTTP.Redirects["pr-12.www.example.com"] != "pr-12.example.com" || web.HTTP.DomainPorts["pr-12.api.example.com"] != 9090 {
		t.Fatalf("redirects = %v ports = %v", web.HTTP.Redirects, web.HTTP.DomainPorts)
	}
	if db := manifest.Services["db"]; db.TCP.PublicPort != nil || db.TCP.NodePort != nil || db.TCP.Port != 5432 {
		t.Fatalf("db = %+v", db.TCP)
	}
	if manifest.Services["dns"].UDP != nil || manifest.Volumes["data"].Backup != nil || manifest.Notifications != nil || manifest.Deploy.AutoUpdate {
		t.Fatalf("manifest kept production-only settings: %+v", manifest)
	}
	if _, err := Preview(&Manifest{Name: "a-very-long-application-name-that-almost-fills-a-dns-label-xx"}, 123456); err == nil {
		t.Fatal("preview name over 63 bytes accepted")
	}
}

func TestCheckPreviewAcceptsPreviewAndRefusesProductionSettings(t *testing.T) {
	build := func() *Manifest {
		return &Manifest{
			Name: "hello",
			Services: map[string]Service{
				"web": {Replicas: 3, HTTP: &HTTP{Port: 8080, HTTPS: true, HealthPath: "/",
					Domains: []string{"example.com", "www.example.com", "*.apps.example.com"}, Redirects: map[string]string{"www.example.com": "example.com"}}},
				"db": {Replicas: 1, TCP: &TCP{Port: 5432}},
			},
		}
	}
	manifest := build()
	if _, err := Preview(manifest, 3); err != nil {
		t.Fatal(err)
	}
	if err := CheckPreview(manifest, 3); err != nil {
		t.Fatalf("CheckPreview(Preview()) = %v", err)
	}
	if err := CheckPreview(manifest, 4); err == nil {
		t.Fatal("preview of another pull request accepted")
	}
	public, node := 5432, 30000
	for name, change := range map[string]func(*Manifest){
		"production domain": func(m *Manifest) { m.Services["web"].HTTP.Domains = []string{"example.com"} },
		"lookalike prefix":  func(m *Manifest) { m.Services["web"].HTTP.Domains = []string{"pr-3example.com"} },
		"redirect target": func(m *Manifest) {
			m.Services["web"].HTTP.Redirects = map[string]string{"pr-3.www.example.com": "example.com"}
		},
		"public listener": func(m *Manifest) { m.Services["web"].HTTP.Public = true },
		"replicas": func(m *Manifest) {
			web := m.Services["web"]
			web.Replicas = 2
			m.Services["web"] = web
		},
		"autoscale": func(m *Manifest) {
			web := m.Services["web"]
			web.Autoscale = &Autoscale{Min: 1, Max: 9, CPUPercent: 50}
			m.Services["web"] = web
		},
		"public port": func(m *Manifest) { m.Services["db"].TCP.PublicPort = &public },
		"node port":   func(m *Manifest) { m.Services["db"].TCP.NodePort = &node },
		"udp":         func(m *Manifest) { m.Services["dns"] = Service{Replicas: 1, UDP: &UDP{Port: 53, NodePort: 5353}} },
		"backup": func(m *Manifest) {
			m.Volumes = map[string]Volume{"data": {Driver: "local", Backup: &VolumeBackup{Schedule: "0 3 * * *", Keep: 1}}}
		},
		"notifications": func(m *Manifest) { m.Notifications = []Notification{{}} },
		"auto update":   func(m *Manifest) { m.Deploy.AutoUpdate = true },
	} {
		manifest := build()
		if _, err := Preview(manifest, 3); err != nil {
			t.Fatal(err)
		}
		change(manifest)
		if err := CheckPreview(manifest, 3); err == nil {
			t.Errorf("%s: CheckPreview accepted it", name)
		}
	}
}
