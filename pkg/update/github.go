package update

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is the GitHub REST API root.
	DefaultBaseURL = "https://api.github.com"
	// DefaultRepo is the repository whose releases publish osd.
	DefaultRepo = "openshift-online/gcp-hcp-ctl"
)

// Asset is a downloadable file attached to a GitHub release.
type Asset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// Release describes a published GitHub release. The endpoint used excludes
// drafts and prereleases.
type Release struct {
	TagName string  `json:"tag_name"`
	Assets  []Asset `json:"assets"`
}

// Client talks to the GitHub REST API for releases. It needs no credentials
// for the public repository; GITHUB_TOKEN is used when present, mainly to
// lift CI rate limits.
type Client struct {
	baseURL string
	repo    string
	http    *http.Client
	token   string
}

// ClientOption customizes a Client.
type ClientOption func(*Client)

// WithBaseURL overrides the GitHub API root, mainly for tests.
func WithBaseURL(url string) ClientOption {
	return func(c *Client) {
		if strings.TrimSpace(url) != "" {
			c.baseURL = strings.TrimSuffix(url, "/")
		}
	}
}

// WithRepo overrides the target repository, mainly for tests.
func WithRepo(repo string) ClientOption {
	return func(c *Client) {
		if strings.TrimSpace(repo) != "" {
			c.repo = repo
		}
	}
}

// WithHTTPClient overrides the HTTP client, mainly for tests.
func WithHTTPClient(httpClient *http.Client) ClientOption {
	return func(c *Client) {
		if httpClient != nil {
			c.http = httpClient
		}
	}
}

// WithToken sets an explicit API token, overriding GITHUB_TOKEN.
func WithToken(token string) ClientOption {
	return func(c *Client) {
		c.token = token
	}
}

// NewClient returns a Client with production defaults.
func NewClient(opts ...ClientOption) *Client {
	client := &Client{
		baseURL: DefaultBaseURL,
		repo:    DefaultRepo,
		http:    &http.Client{Timeout: 5 * time.Minute},
	}
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		client.token = token
	}
	for _, opt := range opts {
		opt(client)
	}
	return client
}

// LatestRelease fetches the newest published, non-prerelease release.
func (c *Client) LatestRelease(ctx context.Context) (*Release, error) {
	url := fmt.Sprintf("%s/repos/%s/releases/latest", c.baseURL, c.repo)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	c.authorize(request)
	response, err := c.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("GitHub API request failed: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API returned %s", response.Status)
	}
	var release Release
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&release); err != nil {
		return nil, fmt.Errorf("parsing GitHub release: %w", err)
	}
	if release.TagName == "" {
		return nil, fmt.Errorf("GitHub release has no tag name")
	}
	return &release, nil
}

// Download streams a release asset to destPath. Asset downloads are not
// authenticated: the URL points at GitHub's object storage, which needs no
// token for public repositories.
func (c *Client) Download(ctx context.Context, url, destPath string) (err error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("downloading %s: %w", filepath.Base(url), err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading %s: %s", filepath.Base(url), response.Status)
	}
	file, err := os.Create(destPath)
	if err != nil {
		return err
	}
	defer func() {
		closeErr := file.Close()
		if err == nil {
			err = closeErr
		}
	}()
	_, err = io.Copy(file, response.Body)
	return err
}

func (c *Client) authorize(request *http.Request) {
	if c.token != "" {
		request.Header.Set("Authorization", "Bearer "+c.token)
	}
}
