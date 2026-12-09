// Package discovery resolves regional and global endpoints from the static
// endpoint-discovery manifest published per environment (see gcp-hcp-infra GCP-1147):
//
//	https://discovery.{env}.gcp-hcp.devshift.net/v2/endpoints.json
//
// Environments without v2 temporarily use /v1/regions.json when v2 returns 404.
//
// {env} is a short label: a known environment name maps to its abbreviation
// (integration -> int), while any other value — a shared dev sector, an
// ephemeral CI run — is used verbatim. That lets one environment value target
// any discovery manifest under gcp-hcp.devshift.net without a separate URL
// override.
//
// The manifest is advisory, not authoritative: it tells a client which endpoints
// to try, but the platform API server still enforces access. Callers that
// already know their endpoints bypass discovery by supplying explicit endpoints
// (flags, environment variables, or the config file).
package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/httpdebug"
)

const (
	// manifestVersion is the current discovery schema this CLI targets.
	manifestVersion = 2
	// legacyV1ManifestVersion is the pre-global-authz schema, resolved only as a
	// fallback while the current schema is published across environments.
	// TODO(GCP-1365): remove with v1 discovery.
	legacyV1ManifestVersion = 1
)

// defaultFetchTimeout bounds a single manifest fetch. Discovery sits on the
// cluster-create critical path, so a hung DNS/CDN lookup must fail fast rather
// than block the command indefinitely.
const defaultFetchTimeout = 10 * time.Second

// maxManifestBytes caps the manifest body read so a hostile or misbehaving
// origin cannot stream an unbounded response into memory.
const maxManifestBytes = 1 << 20

// discoveryDomain is the trusted parent domain for both the manifest URL and
// every endpoint the manifest advertises. It is fixed so that neither an
// environment value nor a manifest entry can redirect the CLI off this domain.
const discoveryDomain = "gcp-hcp.devshift.net"

// Kind selects which endpoint of a region entry to resolve.
type Kind int

const (
	// KindAPI resolves the platform API endpoint (platform_api_endpoint).
	KindAPI Kind = iota
	// KindOIDC resolves the OIDC issuer base URL (oidc_issuer).
	KindOIDC
)

func (kind Kind) String() string {
	switch kind {
	case KindAPI:
		return "platform API endpoint"
	case KindOIDC:
		return "OIDC issuer"
	default:
		return "unknown endpoint"
	}
}

// RegionInfo is a single region entry in the discovery manifest.
type RegionInfo struct {
	OIDCIssuer          string `json:"oidc_issuer" yaml:"oidc_issuer"`
	PlatformAPIEndpoint string `json:"platform_api_endpoint" yaml:"platform_api_endpoint"`
}

// Manifest holds endpoints from either discovery version. SchemaVersion is
// normalized after parsing because v1 uses schema_version:"v1" and v2 uses
// schemaVersion:2. Keys of Regions are public GCP region names.
type Manifest struct {
	SchemaVersion int                   `json:"-"`
	Environment   string                `json:"environment"`
	Regions       map[string]RegionInfo `json:"regions"`
	Global        GlobalEndpoints       `json:"global"`
}

type GlobalEndpoints struct {
	AuthorizationEndpoint string `json:"authorization_endpoint"`
}

// Fetcher retrieves a discovery manifest from a URL and parses it with the
// supplied parser. It is an interface so tests can avoid network access.
type Fetcher interface {
	Fetch(ctx context.Context, manifestURL string, parse func([]byte) (*Manifest, error)) (*Manifest, error)
}

// knownEnvLabels maps friendly environment names (and their common synonyms) to
// the short label used in the discovery hostname. These mirror the stable
// environments in gcp-hcp-infra's terraform/metadata/environments.yaml.
var knownEnvLabels = map[string]string{
	"dev":         "dev",
	"integration": "int",
	"int":         "int",
	"stage":       "stg",
	"staging":     "stg",
	"stg":         "stg",
	"production":  "prd",
	"prod":        "prd",
	"prd":         "prd",
}

// envLabelPattern matches one or more dot-separated DNS labels (lowercase
// alphanumeric and hyphens). It bounds a pass-through environment value so it
// can only extend the discovery hostname — never alter the scheme, the domain
// suffix, or the path.
var envLabelPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

// envLabel resolves an environment value to its discovery subdomain label. A
// known environment name maps to its short form; any other value is used
// verbatim, so a shared dev sector or an ephemeral CI run is reachable with a
// single environment value:
//
//	integration          -> discovery.int.gcp-hcp.devshift.net
//	<infra-id>.dev       -> discovery.<infra-id>.dev.gcp-hcp.devshift.net
//	<run-id>.platform-ci -> discovery.<run-id>.platform-ci.gcp-hcp.devshift.net
func envLabel(environment string) string {
	normalized := strings.ToLower(strings.TrimSpace(environment))
	if label, ok := knownEnvLabels[normalized]; ok {
		return label
	}
	return normalized
}

// manifestBaseURL validates an environment value and returns its trusted HTTPS origin.
func manifestBaseURL(environment string) (string, error) {
	label := envLabel(environment)
	if label == "" {
		return "", fmt.Errorf("env is required to build the discovery manifest URL")
	}
	if !envLabelPattern.MatchString(label) {
		return "", fmt.Errorf("invalid env %q: must be an environment name or a discovery subdomain label", environment)
	}
	return fmt.Sprintf("https://discovery.%s.%s", label, discoveryDomain), nil
}

// ManifestURL builds the discovery manifest URL for an environment value.
func ManifestURL(environment string) (string, error) {
	baseURL, err := manifestBaseURL(environment)
	if err != nil {
		return "", err
	}
	return baseURL + "/v2/endpoints.json", nil
}

// manifestLegacyV1URL builds the pre-v2 discovery URL for temporary compatibility.
// TODO(GCP-1365): remove with v1 discovery.
func manifestLegacyV1URL(environment string) (string, error) {
	baseURL, err := manifestBaseURL(environment)
	if err != nil {
		return "", err
	}
	return baseURL + "/v1/regions.json", nil
}

// EndpointRequiredError explains how a command can obtain a missing endpoint.
// When no environment is selected, discovery cannot run at all, so the message
// names the environment input instead of asking for a region the caller may
// already have supplied. Otherwise it names the region inputs. Endpoint
// overrides stay hidden from help and are not something an end user can supply
// without already knowing a host.
func EndpointRequiredError(kind Kind, environment string) error {
	missing := "platform API endpoint"
	if kind == KindOIDC {
		missing = "OIDC issuer"
	}
	if environment == "" {
		return fmt.Errorf("no %s available: set OSD_ENVIRONMENT (or environment in config) so endpoint discovery can run, or contact support if it persists", missing)
	}
	return fmt.Errorf("no %s available: set --region (or OSD_REGION or region in config) for endpoint discovery, or contact support if it persists", missing)
}

// Resolver resolves endpoints via endpoint discovery. A resolver serves a single
// environment, so it caches that environment's manifest once and shares it across
// regional and global lookups.
type Resolver struct {
	fetcher Fetcher

	cacheMutex     sync.Mutex
	cachedEnv      string
	cachedManifest *Manifest
}

// NewResolver returns a Resolver that fetches discovery manifests over HTTPS.
func NewResolver() *Resolver {
	return newResolver(NewHTTPFetcher(defaultFetchTimeout))
}

// newResolver builds a Resolver around a specific Fetcher. Tests use it to inject
// a fetcher that serves canned manifests without a network call.
func newResolver(fetcher Fetcher) *Resolver {
	return &Resolver{fetcher: fetcher}
}

// Region returns the configured and discovered endpoints for a region. Explicit
// values from cfg take precedence; the manifest supplies missing values.
//
// With no environment or no region, it returns the available explicit values
// without fetching; the caller raises EndpointRequiredError if one is needed.
func (resolver *Resolver) Region(ctx context.Context, cfg *config.Config) (RegionInfo, error) {
	info := RegionInfo{PlatformAPIEndpoint: cfg.APIEndpoint, OIDCIssuer: cfg.OIDCEndpoint}
	if info.PlatformAPIEndpoint != "" && info.OIDCIssuer != "" {
		return info, nil
	}
	if cfg.Environment == "" || cfg.Region == "" {
		return info, nil
	}

	manifest, err := resolver.FetchManifest(ctx, cfg.Environment)
	if err != nil {
		return RegionInfo{}, err
	}
	entry, found := manifest.Regions[cfg.Region]
	if !found {
		// Point the user at the single actionable next step — the command that
		// lists valid regions — rather than inlining the region list.
		return RegionInfo{}, fmt.Errorf("region %q is not available for the selected environment; run 'OSD_ENVIRONMENT=%s osd regions list' to see available regions",
			cfg.Region, strings.ToLower(strings.TrimSpace(cfg.Environment)))
	}
	if info.PlatformAPIEndpoint == "" {
		info.PlatformAPIEndpoint = entry.PlatformAPIEndpoint
	}
	if info.OIDCIssuer == "" {
		info.OIDCIssuer = entry.OIDCIssuer
	}
	return info, nil
}

// AuthorizationInfo is the API endpoint selected for Role and RoleBinding requests.
type AuthorizationInfo struct {
	Endpoint string
}

// Authorization selects the stable global endpoint from the shared discovery
// manifest. A present v2 artifact without the global field is a configuration
// error. An explicit API endpoint always takes precedence.
func (resolver *Resolver) Authorization(ctx context.Context, cfg *config.Config) (AuthorizationInfo, error) {
	if cfg.APIEndpoint != "" {
		return AuthorizationInfo{Endpoint: cfg.APIEndpoint}, nil
	}
	if cfg.Environment == "" {
		return AuthorizationInfo{}, fmt.Errorf("global authorization endpoint discovery requires an environment (OSD_ENVIRONMENT or config)")
	}
	manifest, err := resolver.FetchManifest(ctx, cfg.Environment)
	if err != nil {
		return AuthorizationInfo{}, err
	}
	// TODO(GCP-1365): remove with v1 discovery. A legacy fallback manifest has no
	// global endpoint, so authorization uses the region's platform API endpoint.
	if manifest.SchemaVersion == legacyV1ManifestVersion {
		return resolver.authorizationFromRegion(ctx, cfg)
	}
	if manifest.Global.AuthorizationEndpoint == "" {
		return AuthorizationInfo{}, fmt.Errorf("global authorization endpoint is not configured for the selected environment; check discovery configuration or contact support")
	}
	return AuthorizationInfo{Endpoint: manifest.Global.AuthorizationEndpoint}, nil
}

// authorizationFromRegion derives the authorization endpoint from v1 regional
// discovery, used only while v2 is being rolled out across environments.
// TODO(GCP-1365): remove with v1 discovery.
func (resolver *Resolver) authorizationFromRegion(ctx context.Context, cfg *config.Config) (AuthorizationInfo, error) {
	if cfg.Region == "" {
		return AuthorizationInfo{}, fmt.Errorf("v2 discovery is not available for the selected environment; set --region to use regional discovery")
	}
	info, err := resolver.Region(ctx, cfg)
	if err != nil {
		return AuthorizationInfo{}, err
	}
	if info.PlatformAPIEndpoint == "" {
		return AuthorizationInfo{}, fmt.Errorf("region %q has no platform API endpoint in discovery; check the discovery manifest", cfg.Region)
	}
	return AuthorizationInfo{Endpoint: info.PlatformAPIEndpoint}, nil
}

// FetchManifest loads the environment's manifest once and shares it across every
// discovery consumer. Only a 404 for the current manifest selects the legacy
// manifest; malformed documents, other HTTP errors, and network failures are
// returned.
func (resolver *Resolver) FetchManifest(ctx context.Context, environment string) (*Manifest, error) {
	resolver.cacheMutex.Lock()
	defer resolver.cacheMutex.Unlock()
	if resolver.cachedManifest != nil && resolver.cachedEnv == environment {
		return resolver.cachedManifest, nil
	}

	manifestURL, err := ManifestURL(environment)
	if err != nil {
		return nil, err
	}
	manifest, err := resolver.fetcher.Fetch(ctx, manifestURL, ParseManifest)
	if err != nil {
		// TODO(GCP-1365): remove with v1 discovery. While the current schema is
		// being published across environments, only a 404 falls back to the legacy
		// manifest; every other error is returned.
		var statusErr *HTTPStatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusNotFound {
			return nil, formatDiscoveryError(environment, manifestURL, err)
		}
		legacyV1URL, _ := manifestLegacyV1URL(environment) // environment already validated above.
		manifest, err = resolver.fetcher.Fetch(ctx, legacyV1URL, ParseLegacyV1Manifest)
		if err != nil {
			return nil, formatDiscoveryError(environment, legacyV1URL, err)
		}
	}
	resolver.cachedEnv = environment
	resolver.cachedManifest = manifest
	return manifest, nil
}

func formatDiscoveryError(environment, manifestURL string, err error) error {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		parsedURL, _ := url.Parse(manifestURL) // Manifest URLs are validated before fetching.
		return &discoveryHostNotFoundError{
			environment: environment,
			host:        parsedURL.Hostname(),
			reason:      dnsErr.Err,
			cause:       err,
		}
	}
	return err
}

// discoveryHostNotFoundError keeps the DNS cause available to callers while
// showing a concise, actionable message at the CLI.
type discoveryHostNotFoundError struct {
	environment string
	host        string
	reason      string
	cause       error
}

func (err *discoveryHostNotFoundError) Error() string {
	message := fmt.Sprintf("Could not load endpoint discovery for environment %q.\n  Host: %s\n  Cause: DNS lookup returned %q.\n\nCheck the environment name and whether the discovery service is reachable.", err.environment, err.host, err.reason)
	if envLabel(err.environment) == "dev" {
		message += "\nFor a shared dev environment, select it with OSD_ENVIRONMENT=<infra-id>.dev or the environment config key."
	}
	return message
}

func (err *discoveryHostNotFoundError) Unwrap() error { return err.cause }

// HTTPFetcher fetches a discovery manifest over HTTPS. The manifest is public
// (unauthenticated), so no credentials are attached.
type HTTPFetcher struct {
	httpClient *http.Client
}

// NewHTTPFetcher returns an HTTPFetcher. A zero timeout uses the default.
func NewHTTPFetcher(timeout time.Duration) *HTTPFetcher {
	if timeout <= 0 {
		timeout = defaultFetchTimeout
	}
	return &HTTPFetcher{httpClient: &http.Client{
		Transport: httpdebug.Wrap(nil),
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

// Fetch retrieves a manifest and parses it with the supplied parser.
func (fetcher *HTTPFetcher) Fetch(ctx context.Context, manifestURL string, parse func([]byte) (*Manifest, error)) (*Manifest, error) {
	body, err := fetcher.fetchBody(ctx, manifestURL)
	if err != nil {
		return nil, err
	}
	manifest, err := parse(body)
	if err != nil {
		return nil, fmt.Errorf("parsing discovery manifest %s: %w", manifestURL, err)
	}
	return manifest, nil
}

// HTTPStatusError distinguishes a missing v2 artifact from other fetch errors.
type HTTPStatusError struct {
	URL        string
	StatusCode int
}

func (err *HTTPStatusError) Error() string {
	return fmt.Sprintf("fetching discovery manifest %s: HTTP %d", err.URL, err.StatusCode)
}

func (fetcher *HTTPFetcher) fetchBody(ctx context.Context, manifestURL string) ([]byte, error) {
	if err := validateHTTPSURL(manifestURL); err != nil {
		return nil, fmt.Errorf("invalid discovery manifest URL: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating discovery request for %s: %w", manifestURL, err)
	}

	response, err := fetcher.httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("fetching discovery manifest %s: %w", manifestURL, err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return nil, &HTTPStatusError{URL: manifestURL, StatusCode: response.StatusCode}
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, maxManifestBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading discovery manifest %s: %w", manifestURL, err)
	}
	if len(body) > maxManifestBytes {
		return nil, fmt.Errorf("discovery manifest %s exceeds %d bytes", manifestURL, maxManifestBytes)
	}

	return body, nil
}

// ParseManifest decodes and validates a v2 discovery manifest.
func ParseManifest(data []byte) (*Manifest, error) {
	var wire struct {
		Manifest
		Version int `json:"schemaVersion"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return nil, err
	}
	if wire.Version != manifestVersion {
		return nil, fmt.Errorf("unsupported discovery manifest schemaVersion %d; this CLI supports version %d, upgrade osd", wire.Version, manifestVersion)
	}
	manifest := wire.Manifest
	manifest.SchemaVersion = manifestVersion
	return validateManifest(&manifest)
}

// ParseLegacyV1Manifest decodes and validates a v1 discovery manifest.
// TODO(GCP-1365): remove with v1 discovery.
func ParseLegacyV1Manifest(data []byte) (*Manifest, error) {
	var wire struct {
		Manifest
		Version string `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return nil, err
	}
	if wire.Version != "v1" {
		return nil, fmt.Errorf("unsupported legacy discovery manifest schema_version %q; expected v1", wire.Version)
	}
	manifest := wire.Manifest
	manifest.SchemaVersion = legacyV1ManifestVersion
	return validateManifest(&manifest)
}

// Every advertised endpoint must be HTTPS under the trusted discovery domain.
func validateManifest(manifest *Manifest) (*Manifest, error) {
	if endpoint := manifest.Global.AuthorizationEndpoint; endpoint != "" {
		if err := validateAuthorizationEndpoint(endpoint); err != nil {
			return nil, fmt.Errorf("invalid global.authorization_endpoint: %w", err)
		}
	}
	if err := validateRegions(manifest.Regions); err != nil {
		return nil, err
	}
	return manifest, nil
}

func validateRegions(regions map[string]RegionInfo) error {
	for region, endpoints := range regions {
		if endpoints.PlatformAPIEndpoint != "" {
			if err := validateDiscoveredEndpoint(endpoints.PlatformAPIEndpoint); err != nil {
				return fmt.Errorf("region %q has invalid platform_api_endpoint: %w", region, err)
			}
		}
		if endpoints.OIDCIssuer != "" {
			if err := validateDiscoveredEndpoint(endpoints.OIDCIssuer); err != nil {
				return fmt.Errorf("region %q has invalid oidc_issuer: %w", region, err)
			}
		}
	}
	return nil
}

// A global authorization endpoint is a base URL. Reject path and query values
// before the REST client appends its API path and attaches an identity token.
func validateAuthorizationEndpoint(endpoint string) error {
	if err := validateDiscoveredEndpoint(endpoint); err != nil {
		return err
	}
	parsed, _ := url.Parse(endpoint)
	if (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.ForceQuery {
		return fmt.Errorf("must not include a path or query")
	}
	return nil
}

// validateHTTPSURL requires a well-formed HTTPS URL with a host and no embedded
// credentials or fragment.
func validateHTTPSURL(rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" {
		return fmt.Errorf("must be an HTTPS URL with a host and no credentials or fragment")
	}
	return nil
}

// validateDiscoveredEndpoint ensures a manifest-advertised endpoint is HTTPS and
// a subdomain of (or equal to) the trusted discovery domain.
func validateDiscoveredEndpoint(rawURL string) error {
	if err := validateHTTPSURL(rawURL); err != nil {
		return err
	}
	parsed, _ := url.Parse(rawURL)
	host := strings.ToLower(parsed.Hostname())
	if host != discoveryDomain && !strings.HasSuffix(host, "."+discoveryDomain) {
		return fmt.Errorf("host must be under %s", discoveryDomain)
	}
	return nil
}
