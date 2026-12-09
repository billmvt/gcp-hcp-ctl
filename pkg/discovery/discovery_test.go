package discovery

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
)

// fakeFetcher returns a fixed manifest per URL and counts calls so tests can
// assert caching behavior. When a URL is missing it returns an error.
type fakeFetcher struct {
	manifestsByURL map[string]*Manifest
	bodiesByURL    map[string][]byte
	callsByURL     map[string]int
	err            error
}

func (fetcher *fakeFetcher) Fetch(_ context.Context, manifestURL string, parse func([]byte) (*Manifest, error)) (*Manifest, error) {
	if fetcher.callsByURL == nil {
		fetcher.callsByURL = map[string]int{}
	}
	fetcher.callsByURL[manifestURL]++
	if fetcher.err != nil {
		return nil, fetcher.err
	}
	if body, ok := fetcher.bodiesByURL[manifestURL]; ok {
		return parse(body)
	}
	manifest, ok := fetcher.manifestsByURL[manifestURL]
	if !ok {
		// A missing v2 artifact returns 404 so the resolver falls back to v1.
		if strings.Contains(manifestURL, "/v2/") {
			return nil, &HTTPStatusError{URL: manifestURL, StatusCode: http.StatusNotFound}
		}
		return nil, fmt.Errorf("no manifest for %s", manifestURL)
	}
	return manifest, nil
}

func manifestWith(region, apiEndpoint, oidcIssuer string) *Manifest {
	return &Manifest{
		SchemaVersion: legacyV1ManifestVersion,
		Environment:   "integration",
		Regions: map[string]RegionInfo{
			region: {OIDCIssuer: oidcIssuer, PlatformAPIEndpoint: apiEndpoint},
		},
	}
}

func TestEnvLabel(t *testing.T) {
	cases := map[string]string{
		// Known environments map to their short label.
		"dev":         "dev",
		"integration": "int",
		"int":         "int",
		"stage":       "stg",
		"staging":     "stg",
		"production":  "prd",
		"prod":        "prd",
		"prd":         "prd",
		"INT":         "int",
		"  stage ":    "stg",
		// Anything else is a discovery subdomain, used verbatim (normalized).
		"sandbox.dev":          "sandbox.dev",
		"bff2ec66.platform-ci": "bff2ec66.platform-ci",
		"CUSTOM":               "custom",
	}
	for input, want := range cases {
		if got := envLabel(input); got != want {
			t.Errorf("envLabel(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestManifestURL(t *testing.T) {
	cases := map[string]string{
		"integration":          "https://discovery.int.gcp-hcp.devshift.net/v2/endpoints.json",
		"bff2ec66.platform-ci": "https://discovery.bff2ec66.platform-ci.gcp-hcp.devshift.net/v2/endpoints.json",
		"sandbox.dev":          "https://discovery.sandbox.dev.gcp-hcp.devshift.net/v2/endpoints.json",
	}
	for env, want := range cases {
		got, err := ManifestURL(env)
		if err != nil {
			t.Fatalf("ManifestURL(%q): unexpected error: %v", env, err)
		}
		if got != want {
			t.Errorf("ManifestURL(%q) = %q, want %q", env, got, want)
		}
	}

	// Empty and labels that are not valid DNS subdomains are rejected, so a
	// pass-through --env can only ever extend the discovery hostname.
	for _, env := range []string{"", "foo@example.com", "foo/bar", "foo bar", "foo..bar", "-foo", "foo-"} {
		if _, err := ManifestURL(env); err == nil {
			t.Errorf("expected error for invalid env %q", env)
		}
	}
}

func TestEndpointRequiredError(t *testing.T) {
	// The message names the missing input and the region inputs, without exposing
	// manifest internals or naming hidden endpoint flags.
	hidden := []string{"--env", "--environment", "--api-endpoint", "--oidc-endpoint"}
	tests := []struct {
		name         string
		kind         Kind
		environment  string
		wantContains []string
		wantAbsent   []string
	}{
		{
			name:         "API endpoint missing names region inputs",
			environment:  "production",
			wantContains: []string{"no platform API endpoint available", "--region", "OSD_REGION", "region in config"},
			wantAbsent:   hidden,
		},
		{
			name:         "API endpoint missing with no environment names the environment",
			wantContains: []string{"no platform API endpoint available", "OSD_ENVIRONMENT", "environment in config"},
			wantAbsent:   append([]string{"--region"}, hidden...),
		},
		{
			name:         "OIDC issuer missing names region inputs and not the API message",
			kind:         KindOIDC,
			environment:  "production",
			wantContains: []string{"no OIDC issuer available", "--region", "OSD_REGION"},
			wantAbsent:   append([]string{"platform API endpoint"}, hidden...),
		},
		{
			name:         "OIDC issuer missing with no environment names the environment",
			kind:         KindOIDC,
			wantContains: []string{"no OIDC issuer available", "OSD_ENVIRONMENT", "environment in config"},
			wantAbsent:   append([]string{"--region", "platform API endpoint"}, hidden...),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := EndpointRequiredError(tc.kind, tc.environment)
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q should contain %q", err.Error(), want)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(err.Error(), absent) {
					t.Errorf("error %q should not contain %q", err.Error(), absent)
				}
			}
		})
	}
}

func TestParseLegacyV1Manifest(t *testing.T) {
	valid := []byte(`{"schema_version":"v1","environment":"integration","regions":{"us-central1":{"oidc_issuer":"https://oidc.int.gcp-hcp.devshift.net","platform_api_endpoint":"https://api.int.gcp-hcp.devshift.net"}}}`)
	manifest, err := ParseLegacyV1Manifest(valid)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if manifest.SchemaVersion != legacyV1ManifestVersion {
		t.Errorf("schema version = %d, want v1", manifest.SchemaVersion)
	}
	if manifest.Regions["us-central1"].PlatformAPIEndpoint != "https://api.int.gcp-hcp.devshift.net" {
		t.Errorf("unexpected api endpoint: %q", manifest.Regions["us-central1"].PlatformAPIEndpoint)
	}

	// An ephemeral-CI manifest (self-reported environment "ci", endpoints under
	// platform-ci.gcp-hcp.devshift.net) is accepted: endpoint validation is tied
	// to the shared discovery domain, not a per-environment label.
	ci := []byte(`{"schema_version":"v1","environment":"ci","regions":{"us-west1":{"oidc_issuer":"https://oidc.e2e-reg-us-w1-x.platform-ci.gcp-hcp.devshift.net","platform_api_endpoint":"https://platform-api-us-west1-x.platform-ci.gcp-hcp.devshift.net"}}}`)
	if _, err := ParseLegacyV1Manifest(ci); err != nil {
		t.Errorf("CI manifest should parse: %v", err)
	}

	if _, err := ParseLegacyV1Manifest([]byte(`{"schema_version":"v3","regions":{}}`)); err == nil {
		t.Error("expected error for unrecognized schema version")
	}
	if _, err := ParseLegacyV1Manifest([]byte(`{"schemaVersion":2,"regions":{}}`)); err == nil {
		t.Error("expected v1 parser to reject a v2 manifest")
	}
	if _, err := ParseLegacyV1Manifest([]byte(`not json`)); err == nil {
		t.Error("expected error for invalid JSON")
	}
	// Every advertised endpoint must be HTTPS, carry no credentials, and sit under
	// the trusted discovery domain.
	for _, data := range []string{
		`{"schema_version":"v1","environment":"integration","regions":{"us-central1":{"oidc_issuer":"http://oidc.int.gcp-hcp.devshift.net","platform_api_endpoint":"https://api.int.gcp-hcp.devshift.net"}}}`,
		`{"schema_version":"v1","environment":"integration","regions":{"us-central1":{"oidc_issuer":"https://oidc.int.gcp-hcp.devshift.net","platform_api_endpoint":"https://user@api.int.gcp-hcp.devshift.net"}}}`,
		`{"schema_version":"v1","environment":"integration","regions":{"us-central1":{"oidc_issuer":"https://oidc.int.gcp-hcp.devshift.net","platform_api_endpoint":"https://attacker.example.com"}}}`,
	} {
		if _, err := ParseLegacyV1Manifest([]byte(data)); err == nil {
			t.Errorf("expected error for malformed manifest %s", data)
		}
	}
}

func TestHTTPFetcher(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/regions.json":
			fmt.Fprint(w, `{"schema_version":"v1","environment":"integration","regions":{"us-central1":{"oidc_issuer":"https://oidc.int.gcp-hcp.devshift.net","platform_api_endpoint":"https://api.int.gcp-hcp.devshift.net"}}}`)
		case "/v2/endpoints.json":
			fmt.Fprint(w, `{"schemaVersion":2,"environment":"integration","global":{"authorization_endpoint":"https://authz.int.gcp-hcp.devshift.net"},"regions":{}}`)
		case "/large":
			fmt.Fprint(w, strings.Repeat("x", maxManifestBytes+1))
		case "/redirect":
			http.Redirect(w, r, "http://example.com/manifest", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	fetcher := NewHTTPFetcher(0)
	fetcher.httpClient.Transport = server.Client().Transport
	if _, err := fetcher.Fetch(context.Background(), server.URL+"/v1/regions.json", ParseLegacyV1Manifest); err != nil {
		t.Fatalf("valid HTTPS manifest: %v", err)
	}
	if _, err := fetcher.Fetch(context.Background(), server.URL+"/v2/endpoints.json", ParseManifest); err != nil {
		t.Fatalf("valid HTTPS v2 manifest: %v", err)
	}
	if _, err := fetcher.Fetch(context.Background(), server.URL+"/missing", ParseManifest); err == nil {
		t.Fatal("expected missing manifest error")
	} else {
		var statusErr *HTTPStatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusNotFound {
			t.Fatalf("expected typed 404, got %v", err)
		}
	}
	for _, target := range []string{"http://example.com/manifest", server.URL + "/large", server.URL + "/redirect"} {
		if _, err := fetcher.Fetch(context.Background(), target, ParseManifest); err == nil {
			t.Errorf("expected error for %s", target)
		}
	}
}

func TestRegion(t *testing.T) {
	derivedURL := "https://discovery.int.gcp-hcp.devshift.net/v1/regions.json"
	v2URL := "https://discovery.int.gcp-hcp.devshift.net/v2/endpoints.json"
	newFetcher := func() *fakeFetcher {
		return &fakeFetcher{manifestsByURL: map[string]*Manifest{
			derivedURL: manifestWith("us-central1", "https://api.int.gcp-hcp.devshift.net", "https://oidc.int.gcp-hcp.devshift.net"),
		}}
	}

	t.Run("no environment returns the explicit values without fetching", func(t *testing.T) {
		fetcher := newFetcher()
		got, err := newResolver(fetcher).Region(context.Background(), &config.Config{
			Region:       "us-central1",
			APIEndpoint:  "https://explicit-api",
			OIDCEndpoint: "https://explicit-oidc",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.PlatformAPIEndpoint != "https://explicit-api" || got.OIDCIssuer != "https://explicit-oidc" {
			t.Errorf("got %+v, want the explicit values", got)
		}
		if len(fetcher.callsByURL) != 0 {
			t.Errorf("expected no fetch, got %v", fetcher.callsByURL)
		}
	})

	t.Run("explicit API combines with discovered OIDC", func(t *testing.T) {
		fetcher := newFetcher()
		got, err := newResolver(fetcher).Region(context.Background(), &config.Config{
			Region: "us-central1", Environment: "integration", APIEndpoint: "https://explicit-api",
		})
		if err != nil {
			t.Fatal(err)
		}
		if got.PlatformAPIEndpoint != "https://explicit-api" || got.OIDCIssuer != "https://oidc.int.gcp-hcp.devshift.net" {
			t.Errorf("got %+v, want explicit API and discovered OIDC", got)
		}
		if calls := fetcher.callsByURL[derivedURL]; calls != 1 {
			t.Errorf("expected one fetch, got %d", calls)
		}
		if calls := fetcher.callsByURL[v2URL]; calls != 1 {
			t.Errorf("expected one v2 check, got %d", calls)
		}
	})

	t.Run("explicit OIDC combines with discovered API", func(t *testing.T) {
		fetcher := newFetcher()
		got, err := newResolver(fetcher).Region(context.Background(), &config.Config{
			Region: "us-central1", Environment: "integration", OIDCEndpoint: "https://explicit-oidc",
		})
		if err != nil {
			t.Fatal(err)
		}
		if got.PlatformAPIEndpoint != "https://api.int.gcp-hcp.devshift.net" || got.OIDCIssuer != "https://explicit-oidc" {
			t.Errorf("got %+v, want discovered API and explicit OIDC", got)
		}
		if calls := fetcher.callsByURL[derivedURL]; calls != 1 {
			t.Errorf("expected one fetch, got %d", calls)
		}
		if calls := fetcher.callsByURL[v2URL]; calls != 1 {
			t.Errorf("expected one v2 check, got %d", calls)
		}
	})

	t.Run("both explicit endpoints skip discovery", func(t *testing.T) {
		fetcher := newFetcher()
		got, err := newResolver(fetcher).Region(context.Background(), &config.Config{
			Environment: "integration", APIEndpoint: "https://explicit-api", OIDCEndpoint: "https://explicit-oidc",
		})
		if err != nil {
			t.Fatal(err)
		}
		if got.PlatformAPIEndpoint != "https://explicit-api" || got.OIDCIssuer != "https://explicit-oidc" {
			t.Errorf("got %+v, want both explicit endpoints", got)
		}
		if len(fetcher.callsByURL) != 0 {
			t.Errorf("both explicit endpoints should skip fetch, got %v", fetcher.callsByURL)
		}
	})

	t.Run("environment and region discover both endpoints in one fetch", func(t *testing.T) {
		fetcher := newFetcher()
		got, err := newResolver(fetcher).Region(context.Background(), &config.Config{Region: "us-central1", Environment: "integration"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.PlatformAPIEndpoint != "https://api.int.gcp-hcp.devshift.net" || got.OIDCIssuer != "https://oidc.int.gcp-hcp.devshift.net" {
			t.Errorf("got %+v, want the discovered endpoints", got)
		}
		if calls := fetcher.callsByURL[derivedURL]; calls != 1 {
			t.Errorf("expected 1 fetch, got %d", calls)
		}
		if calls := fetcher.callsByURL[v2URL]; calls != 1 {
			t.Errorf("expected one v2 check, got %d", calls)
		}
	})

	t.Run("environment without region returns empty without fetching", func(t *testing.T) {
		fetcher := newFetcher()
		got, err := newResolver(fetcher).Region(context.Background(), &config.Config{Environment: "integration"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.PlatformAPIEndpoint != "" || got.OIDCIssuer != "" {
			t.Errorf("got %+v, want empty", got)
		}
		if len(fetcher.callsByURL) != 0 {
			t.Errorf("expected no fetch, got %v", fetcher.callsByURL)
		}
	})

	t.Run("a region may advertise only one of the endpoints", func(t *testing.T) {
		fetcher := &fakeFetcher{manifestsByURL: map[string]*Manifest{
			derivedURL: manifestWith("us-central1", "https://api.int.gcp-hcp.devshift.net", ""),
		}}
		got, err := newResolver(fetcher).Region(context.Background(), &config.Config{Region: "us-central1", Environment: "integration"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.PlatformAPIEndpoint == "" || got.OIDCIssuer != "" {
			t.Errorf("got %+v, want api set and oidc empty", got)
		}
	})

	t.Run("fetch failure is returned, not swallowed", func(t *testing.T) {
		_, err := newResolver(&fakeFetcher{err: fmt.Errorf("network down")}).
			Region(context.Background(), &config.Config{Region: "us-central1", Environment: "integration"})
		if err == nil || !strings.Contains(err.Error(), "network down") {
			t.Errorf("expected wrapped fetch error, got %v", err)
		}
	})

	t.Run("region not in manifest is an error pointing at regions list", func(t *testing.T) {
		_, err := newResolver(newFetcher()).Region(context.Background(), &config.Config{Region: "europe-west1", Environment: " integration "})
		if err == nil {
			t.Fatal("expected error for region not in manifest")
		}
		if !strings.Contains(err.Error(), "europe-west1") || !strings.Contains(err.Error(), "OSD_ENVIRONMENT=integration") || !strings.Contains(err.Error(), "osd regions list") || strings.Contains(err.Error(), "--env") {
			t.Errorf("error should name the region and suggest the regions list command without naming the hidden flag, got %v", err)
		}
	})
}

func TestFetchManifest(t *testing.T) {
	derivedURL := "https://discovery.int.gcp-hcp.devshift.net/v1/regions.json"
	v2URL := "https://discovery.int.gcp-hcp.devshift.net/v2/endpoints.json"

	t.Run("unresolved discovery hostname gives a formatted error", func(t *testing.T) {
		for _, tc := range []struct {
			environment string
			devHint     string
		}{
			{environment: "dev", devHint: "\nFor a shared dev environment, select it with OSD_ENVIRONMENT=<infra-id>.dev or the environment config key."},
			{environment: "integration"},
		} {
			t.Run(tc.environment, func(t *testing.T) {
				manifestURL, err := ManifestURL(tc.environment)
				if err != nil {
					t.Fatal(err)
				}
				host, err := url.Parse(manifestURL)
				if err != nil {
					t.Fatal(err)
				}
				dnsErr := &net.DNSError{Err: "no such host", Name: host.Hostname(), IsNotFound: true}
				fetcher := &fakeFetcher{err: fmt.Errorf("fetching discovery manifest %s: %w", manifestURL, &url.Error{
					Op: "Get", URL: manifestURL, Err: dnsErr,
				})}
				_, err = newResolver(fetcher).FetchManifest(context.Background(), tc.environment)
				if err == nil {
					t.Fatal("expected DNS error")
				}
				want := fmt.Sprintf("Could not load endpoint discovery for environment %q.\n  Host: %s\n  Cause: DNS lookup returned %q.\n\nCheck the environment name and whether the discovery service is reachable.%s", tc.environment, host.Hostname(), dnsErr.Err, tc.devHint)
				if err.Error() != want {
					t.Errorf("error = %q, want %q", err, want)
				}
				if !errors.Is(err, dnsErr) {
					t.Errorf("error does not wrap the DNS cause: %v", err)
				}
			})
		}
	})

	t.Run("derives URL from environment", func(t *testing.T) {
		fetcher := &fakeFetcher{manifestsByURL: map[string]*Manifest{
			derivedURL: manifestWith("us-central1", "https://api.int.gcp-hcp.devshift.net", "https://oidc.int.gcp-hcp.devshift.net"),
		}}
		manifest, err := newResolver(fetcher).FetchManifest(context.Background(), "integration")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if manifest.Regions["us-central1"].PlatformAPIEndpoint != "https://api.int.gcp-hcp.devshift.net" {
			t.Errorf("unexpected manifest: %+v", manifest)
		}
	})

	t.Run("shares the resolver cache across regional and authorization lookups", func(t *testing.T) {
		fetcher := &fakeFetcher{manifestsByURL: map[string]*Manifest{
			derivedURL: manifestWith("us-central1", "https://api.int.gcp-hcp.devshift.net", "https://oidc.int.gcp-hcp.devshift.net"),
		}}
		resolver := newResolver(fetcher)
		if _, err := resolver.FetchManifest(context.Background(), "integration"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, err := resolver.Region(context.Background(), &config.Config{Region: "us-central1", Environment: "integration"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, err := resolver.Authorization(context.Background(), &config.Config{Region: "us-central1", Environment: "integration"}); err != nil {
			t.Fatalf("unexpected authorization fallback error: %v", err)
		}
		if calls := fetcher.callsByURL[derivedURL]; calls != 1 {
			t.Errorf("expected 1 fetch (cached), got %d", calls)
		}
		if calls := fetcher.callsByURL[v2URL]; calls != 1 {
			t.Errorf("expected 1 v2 check (cached), got %d", calls)
		}
	})

	t.Run("empty environment is an error", func(t *testing.T) {
		if _, err := newResolver(&fakeFetcher{}).FetchManifest(context.Background(), ""); err == nil {
			t.Error("expected error when environment is empty")
		}
	})
}

func TestFetchManifestUsesVersionSpecificParser(t *testing.T) {
	v2URL, _ := ManifestURL("integration")
	v1URL, _ := manifestLegacyV1URL("integration")
	for _, tc := range []struct {
		name        string
		bodies      map[string][]byte
		wantVersion int
		wantV1Calls int
		wantError   bool
	}{
		{
			name: "v2",
			bodies: map[string][]byte{
				v2URL: []byte(`{"schemaVersion":2,"regions":{}}`),
			},
			wantVersion: manifestVersion,
		},
		{
			name: "v1 after v2 404",
			bodies: map[string][]byte{
				v1URL: []byte(`{"schema_version":"v1","regions":{}}`),
			},
			wantVersion: legacyV1ManifestVersion,
			wantV1Calls: 1,
		},
		{
			name: "invalid v2 does not fall back",
			bodies: map[string][]byte{
				v2URL: []byte(`{"schema_version":"v1","regions":{}}`),
				v1URL: []byte(`{"schema_version":"v1","regions":{}}`),
			},
			wantError: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetcher := &fakeFetcher{bodiesByURL: tc.bodies}
			manifest, err := newResolver(fetcher).FetchManifest(context.Background(), "integration")
			if tc.wantError {
				if err == nil {
					t.Fatal("expected a parsing error")
				}
			} else if err != nil || manifest.SchemaVersion != tc.wantVersion {
				t.Fatalf("manifest = %+v, error = %v; want schema version %d", manifest, err, tc.wantVersion)
			}
			if fetcher.callsByURL[v2URL] != 1 || fetcher.callsByURL[v1URL] != tc.wantV1Calls {
				t.Fatalf("unexpected discovery fetches: %v", fetcher.callsByURL)
			}
		})
	}
}

func TestV2DiscoveryIsSharedByAllResources(t *testing.T) {
	v2URL, _ := ManifestURL("integration")
	v1URL, _ := manifestLegacyV1URL("integration")
	fetcher := &fakeFetcher{
		manifestsByURL: map[string]*Manifest{v2URL: {
			SchemaVersion: 2,
			Environment:   "integration",
			Global:        GlobalEndpoints{AuthorizationEndpoint: "https://authz.int.gcp-hcp.devshift.net"},
			Regions: map[string]RegionInfo{
				"us-central1": {
					PlatformAPIEndpoint: "https://api-v2.int.gcp-hcp.devshift.net",
					OIDCIssuer:          "https://oidc-v2.int.gcp-hcp.devshift.net",
				},
			},
		}, v1URL: manifestWith("us-central1", "https://api-v1.int.gcp-hcp.devshift.net", "")},
	}
	resolver := newResolver(fetcher)
	ctx := context.Background()
	manifest, err := resolver.FetchManifest(ctx, "integration") // regions list
	if err != nil || manifest.SchemaVersion != manifestVersion || manifest.Regions["us-central1"].PlatformAPIEndpoint != "https://api-v2.int.gcp-hcp.devshift.net" {
		t.Fatalf("v2 regions manifest: %+v, %v", manifest, err)
	}
	regional, err := resolver.Region(ctx, &config.Config{Environment: "integration", Region: "us-central1"}) // cluster and nodepool
	if err != nil || regional.PlatformAPIEndpoint != "https://api-v2.int.gcp-hcp.devshift.net" || regional.OIDCIssuer != "https://oidc-v2.int.gcp-hcp.devshift.net" {
		t.Fatalf("v2 regional endpoints: %+v, %v", regional, err)
	}
	authorization, err := resolver.Authorization(ctx, &config.Config{Environment: "integration"}) // role and rolebinding
	if err != nil || authorization.Endpoint != "https://authz.int.gcp-hcp.devshift.net" {
		t.Fatalf("v2 authorization endpoint: %+v, %v", authorization, err)
	}
	if fetcher.callsByURL[v2URL] != 1 || fetcher.callsByURL[v1URL] != 0 {
		t.Fatalf("v2 should be fetched once without v1 fallback: %v", fetcher.callsByURL)
	}
}

func TestRegionDoesNotFallbackOnV2Failure(t *testing.T) {
	v2URL, _ := ManifestURL("integration")
	v1URL, _ := manifestLegacyV1URL("integration")
	for _, failure := range []error{
		&HTTPStatusError{URL: v2URL, StatusCode: http.StatusServiceUnavailable},
		errors.New("unsupported discovery schemaVersion 3"),
	} {
		fetcher := &fakeFetcher{
			err: failure,
			manifestsByURL: map[string]*Manifest{
				v1URL: manifestWith("us-central1", "https://api-v1.int.gcp-hcp.devshift.net", ""),
			},
		}
		_, err := newResolver(fetcher).Region(context.Background(), &config.Config{Environment: "integration", Region: "us-central1"})
		if !errors.Is(err, failure) || fetcher.callsByURL[v2URL] != 1 || fetcher.callsByURL[v1URL] != 0 {
			t.Fatalf("v2 failure %v was hidden: %v, calls: %v", failure, err, fetcher.callsByURL)
		}
	}
}

func TestParseManifestV2(t *testing.T) {
	valid := []byte(`{"schemaVersion":2,"environment":"dev","global":{"authorization_endpoint":"https://authz.ck1104.dev.gcp-hcp.devshift.net"},"regions":{"us-central1":{"platform_api_endpoint":"https://api-c1.dev.gcp-hcp.devshift.net","oidc_issuer":"https://oidc-c1.dev.gcp-hcp.devshift.net"}}}`)
	manifest, err := ParseManifest(valid)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Global.AuthorizationEndpoint != "https://authz.ck1104.dev.gcp-hcp.devshift.net" {
		t.Fatal(manifest.Global)
	}
	if manifest.SchemaVersion != manifestVersion {
		t.Fatalf("schema version = %d, want v2", manifest.SchemaVersion)
	}
	for _, input := range []string{
		`{"schema_version":"v1","regions":{}}`,
		`{"schemaVersion":3,"regions":{}}`,
		`{"schemaVersion":2,"global":{"authorization_endpoint":"http://authz.dev.gcp-hcp.devshift.net"}}`,
		`{"schemaVersion":2,"global":{"authorization_endpoint":"https://attacker.example.com"}}`,
		`{"schemaVersion":2,"global":{"authorization_endpoint":"https://authz.int.gcp-hcp.devshift.net/other"}}`,
		`{"schemaVersion":2,"global":{"authorization_endpoint":"https://authz.int.gcp-hcp.devshift.net?token=secret"}}`,
		`{"schemaVersion":2,"regions":{"us-central1":{"platform_api_endpoint":"https://attacker.example.com"}}}`,
	} {
		if _, err := ParseManifest([]byte(input)); err == nil {
			t.Errorf("accepted invalid manifest %s", input)
		}
	}
	if _, err := ParseManifest([]byte(`{"schemaVersion":3}`)); err == nil || !strings.Contains(err.Error(), "unsupported discovery manifest") {
		t.Fatalf("unsupported schema error: %v", err)
	}
}

func TestAuthorizationResolution(t *testing.T) {
	v2URL, err := ManifestURL("integration")
	if err != nil {
		t.Fatal(err)
	}
	if v2URL != "https://discovery.int.gcp-hcp.devshift.net/v2/endpoints.json" {
		t.Fatal(v2URL)
	}
	v1URL, _ := manifestLegacyV1URL("integration")
	fetcher := &fakeFetcher{
		manifestsByURL: map[string]*Manifest{v2URL: {
			SchemaVersion: 2,
			Global:        GlobalEndpoints{AuthorizationEndpoint: "https://authz.int.gcp-hcp.devshift.net"},
			Regions: map[string]RegionInfo{
				"us-central1": {PlatformAPIEndpoint: "https://api-c1.int.gcp-hcp.devshift.net"},
			},
		}, v1URL: manifestWith("us-central1", "https://api-c1.int.gcp-hcp.devshift.net", "")},
	}
	resolver := newResolver(fetcher)
	ctx := context.Background()
	global, err := resolver.Authorization(ctx, &config.Config{Environment: "integration"})
	if err != nil || global.Endpoint != "https://authz.int.gcp-hcp.devshift.net" {
		t.Fatalf("global without region: %+v, %v", global, err)
	}
	// A promotion changes regional data in a freshly published manifest but
	// leaves the customer-facing URL unchanged.
	promoted := &fakeFetcher{manifestsByURL: map[string]*Manifest{v2URL: {
		SchemaVersion: 2,
		Global:        GlobalEndpoints{AuthorizationEndpoint: global.Endpoint},
		Regions: map[string]RegionInfo{
			"us-central1": {PlatformAPIEndpoint: "https://new-leader.int.gcp-hcp.devshift.net"},
		},
	}}}
	again, err := newResolver(promoted).Authorization(ctx, &config.Config{Environment: "integration", Region: "us-central1"})
	if err != nil || again != global {
		t.Fatalf("endpoint changed after promotion: %+v, %v", again, err)
	}
	_, err = resolver.Authorization(ctx, &config.Config{Environment: "integration", Region: "us-central1"})
	if err != nil {
		t.Fatal(err)
	}
	if calls := fetcher.callsByURL[v2URL]; calls != 1 {
		t.Fatalf("expected cached v2 manifest, got %d fetches", calls)
	}
	// Explicit endpoints bypass discovery, including its schema errors.
	overrideFetcher := &fakeFetcher{err: errors.New("unsupported schema")}
	override, err := newResolver(overrideFetcher).Authorization(ctx, &config.Config{Environment: "integration", APIEndpoint: "https://explicit.example.com"})
	if err != nil || override.Endpoint != "https://explicit.example.com" {
		t.Fatalf("override: %+v, %v", override, err)
	}
	if len(overrideFetcher.callsByURL) != 0 {
		t.Fatalf("explicit endpoint still fetched discovery: %v", overrideFetcher.callsByURL)
	}
	withoutEnv, err := newResolver(overrideFetcher).Authorization(ctx, &config.Config{Region: "us-central1"})
	if withoutEnv.Endpoint != "" || err == nil || !strings.Contains(err.Error(), "OSD_ENVIRONMENT") || strings.Contains(err.Error(), "--env") {
		t.Fatalf("missing environment: %+v, %v", withoutEnv, err)
	}

	for _, test := range []struct {
		name         string
		manifest     *Manifest
		region       string
		wantEndpoint string
		wantError    string
		wantV1Fetch  int
	}{
		{name: "v2 absent without region", wantError: "set --region to use regional discovery", wantV1Fetch: 1},
		{name: "v2 absent with inherited follower region", region: "us-east4", wantEndpoint: "https://api-e4.int.gcp-hcp.devshift.net", wantV1Fetch: 1},
		{name: "global omitted without region", manifest: &Manifest{SchemaVersion: 2}, wantError: "global authorization endpoint is not configured"},
		{name: "global omitted with inherited follower region", manifest: &Manifest{SchemaVersion: 2, Regions: map[string]RegionInfo{
			"us-east4": {PlatformAPIEndpoint: "https://api-e4.int.gcp-hcp.devshift.net"},
		}}, region: "us-east4", wantError: "global authorization endpoint is not configured"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fetcher := &fakeFetcher{manifestsByURL: map[string]*Manifest{
				v1URL: manifestWith("us-east4", "https://api-e4.int.gcp-hcp.devshift.net", ""),
			}}
			if test.manifest != nil {
				fetcher.manifestsByURL[v2URL] = test.manifest
			}
			info, err := newResolver(fetcher).Authorization(ctx, &config.Config{Environment: "integration", Region: test.region})
			if test.wantError != "" {
				if info.Endpoint != "" || err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("expected %q, got %+v, %v", test.wantError, info, err)
				}
			} else if err != nil || info.Endpoint != test.wantEndpoint {
				t.Fatalf("expected endpoint %q, got %+v, %v", test.wantEndpoint, info, err)
			}
			if fetcher.callsByURL[v1URL] != test.wantV1Fetch || fetcher.callsByURL[v2URL] != 1 {
				t.Fatalf("unexpected discovery fetches: %v", fetcher.callsByURL)
			}
		})
	}
}

func TestAuthorizationDoesNotFallbackOnDiscoveryFailure(t *testing.T) {
	for _, failure := range []error{
		&HTTPStatusError{URL: "https://discovery.int.gcp-hcp.devshift.net/v2/endpoints.json", StatusCode: http.StatusServiceUnavailable},
		errors.New("unsupported discovery schemaVersion 3"),
	} {
		fetcher := &fakeFetcher{err: failure}
		_, err := newResolver(fetcher).Authorization(context.Background(), &config.Config{Environment: "integration", Region: "us-central1"})
		if !errors.Is(err, failure) || len(fetcher.callsByURL) != 1 {
			t.Fatalf("failure %v was hidden: %v, calls: %v", failure, err, fetcher.callsByURL)
		}
	}
}
