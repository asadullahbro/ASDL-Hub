package handlers

import (
	"strings"
	"testing"
)

func TestImageBelongsToRepo(t *testing.T) {
	cases := []struct {
		image, repo string
		ok          bool
	}{
		{"ghcr.io/asadullahbro/simplebanking-backend:4b91165", "asadullahbro/SimpleBanking-backend", true},
		{"ghcr.io/asadullahbro/simplebanking-backend", "asadullahbro/SimpleBanking-backend", true},
		{"ghcr.io/asadullahbro/simplebanking-backend/api:v1", "asadullahbro/SimpleBanking-backend", true},
		{"ghcr.io/asadullahbro/simplebanking-backend@sha256:abc", "asadullahbro/SimpleBanking-backend", true},
		{"ghcr.io/asadullahbro/simplebanking-backend-evil:v1", "asadullahbro/SimpleBanking-backend", false},
		{"ghcr.io/someoneelse/tool:v1", "asadullahbro/SimpleBanking-backend", false},
		{"docker.io/library/nginx:latest", "asadullahbro/SimpleBanking-backend", false},
		{"ghcr.io/asadullahbro/simplebanking-backend:v1", "", false},
	}
	for _, tc := range cases {
		if got := imageBelongsToRepo(tc.image, tc.repo); got != tc.ok {
			t.Errorf("imageBelongsToRepo(%q, %q) = %v, want %v", tc.image, tc.repo, got, tc.ok)
		}
	}
}

func TestAuthorizedEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name, claim, request string
		allowed              bool
	}{
		{"missing claim cannot be supplied by request", "", "production", false},
		{"missing claim and request", "", "", false},
		{"matching claim", "production", "production", true},
		{"omitted request uses claim", "production", "", true},
		{"request cannot override claim", "staging", "production", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := authorizedEnvironment(tc.claim, tc.request)
			if ok != tc.allowed || got != tc.claim {
				t.Fatalf("authorizedEnvironment(%q, %q) = %q, %v", tc.claim, tc.request, got, ok)
			}
		})
	}
}

func TestNormalizeImage(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"ghcr.io/owner/app:v1", "ghcr.io/owner/app:v1"},
		{"ghcr.io/owner/app:v1:extra", "ghcr.io/owner/app:v1"},
		{"registry.example:5000/owner/app:v1", "registry.example:5000/owner/app:v1"},
		{"registry.example:5000/owner/app:v1:extra", "registry.example:5000/owner/app:v1"},
		{"ghcr.io/owner/app@sha256:abc", "ghcr.io/owner/app@sha256:abc"},
		{"ghcr.io/owner/app:v1@sha256:abc", "ghcr.io/owner/app:v1@sha256:abc"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			if got := normalizeImage(tc.input); got != tc.want {
				t.Fatalf("normalizeImage(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestEnvironmentError_ExplainsTheFix(t *testing.T) {
	none := environmentError("", "")
	if !strings.Contains(none, "no GitHub Actions environment") || !strings.Contains(none, "environment: production") {
		t.Errorf("message = %q", none)
	}
	mismatch := environmentError("staging", "production")
	if !strings.Contains(mismatch, `"staging"`) || !strings.Contains(mismatch, `"production"`) || !strings.Contains(mismatch, "environment: production") {
		t.Errorf("message = %q", mismatch)
	}
}
