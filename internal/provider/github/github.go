package github

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/provider"
)

const (
	// DefaultBaseURL is the standard public GitHub API root.
	DefaultBaseURL = "https://api.github.com"
	// GitHubAPIVersion is the recommended GitHub API version header.
	GitHubAPIVersion = "2022-11-28"
)

var (
	// ErrInvalidTargetURL is returned when target URL cannot be parsed into owner/repo.
	ErrInvalidTargetURL = errors.New("invalid GitHub target URL: must specify owner or owner/repo")
	// ErrInstallationNotFound is returned when no GitHub App installation is found for the target.
	ErrInstallationNotFound = errors.New("github app installation not found for target")
	// errNoInstallationAtEndpoint is a 404 from one installation lookup endpoint.
	errNoInstallationAtEndpoint = errors.New("no installation at endpoint")
)

type cachedToken struct {
	token     string
	expiresAt time.Time
}

// Client implements provider.GitProvider and provider.RenovateTokenProvider for GitHub.
type Client struct {
	baseURL    string
	authMethod provider.AuthMethod
	appID      int64
	privateKey *rsa.PrivateKey
	pat        string
	httpClient *http.Client

	mu         sync.Mutex
	tokenCache map[string]cachedToken
	appSlug    string
	appHTMLURL string
}

// Compile-time interface conformance checks.
var (
	_ provider.GitProvider           = (*Client)(nil)
	_ provider.RenovateTokenProvider = (*Client)(nil)
	_ provider.RunnerJobsLister      = (*Client)(nil)
	_ provider.RunnerLister          = (*Client)(nil)
)

// ClientOption configures a GitHub Client.
type ClientOption func(*Client)

// WithBaseURL overrides the GitHub API base URL (useful for testing and GHE).
func WithBaseURL(rawURL string) ClientOption {
	return func(c *Client) {
		if rawURL != "" {
			c.baseURL = strings.TrimRight(rawURL, "/")
		}
	}
}

// WithHTTPClient overrides the default HTTP client.
func WithHTTPClient(client *http.Client) ClientOption {
	return func(c *Client) {
		if client != nil {
			c.httpClient = client
		}
	}
}

// NewAppProvider creates a GitHub provider using GitHub App authentication.
func NewAppProvider(appID int64, pemPrivateKey string, opts ...ClientOption) (*Client, error) {
	key, err := ParseRSAPrivateKey([]byte(pemPrivateKey))
	if err != nil {
		return nil, fmt.Errorf("parsing GitHub App private key: %w", err)
	}

	c := &Client{
		baseURL:    DefaultBaseURL,
		authMethod: provider.AuthMethodGitHubApp,
		appID:      appID,
		privateKey: key,
		httpClient: &http.Client{Timeout: 30 * time.Second, Transport: provider.NewRateLimitTransport("github", http.DefaultTransport)},
		tokenCache: make(map[string]cachedToken),
	}

	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

// NewPATProvider creates a GitHub provider using Personal Access Token authentication.
func NewPATProvider(pat string, opts ...ClientOption) (*Client, error) {
	if strings.TrimSpace(pat) == "" {
		return nil, fmt.Errorf("%w: PAT cannot be empty", provider.ErrMissingCredentials)
	}

	c := &Client{
		baseURL:    DefaultBaseURL,
		authMethod: provider.AuthMethodPAT,
		pat:        pat,
		httpClient: &http.Client{Timeout: 30 * time.Second, Transport: provider.NewRateLimitTransport("github", http.DefaultTransport)},
		tokenCache: make(map[string]cachedToken),
	}

	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

// ScalingMode returns ScalingWebhook because GitHub uses workflow_job webhooks.
func (c *Client) ScalingMode() provider.ScalingMode {
	return provider.ScalingWebhook
}

// ValidateCredentials verifies the credentials against the GitHub API.
func (c *Client) ValidateCredentials(ctx context.Context) error {
	var req *http.Request
	var err error

	if c.authMethod == provider.AuthMethodGitHubApp {
		jwt, err := GenerateAppJWT(c.appID, c.privateKey, time.Now())
		if err != nil {
			return fmt.Errorf("generating app JWT: %w", err)
		}
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/app", nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+jwt)
	} else {
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/user", nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+c.pat)
	}

	c.setCommonHeaders(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("calling GitHub API: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("GitHub credentials validation failed (status %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// GetRegistrationToken retrieves a short-lived runner registration token.
func (c *Client) GetRegistrationToken(ctx context.Context, scope provider.RegistrationScope, targetURL string) (string, error) {
	owner, repo, err := parseTargetURL(targetURL)
	if err != nil {
		return "", err
	}

	authToken, err := c.getAuthBearerToken(ctx, owner, repo)
	if err != nil {
		return "", err
	}

	var endpoint string
	switch scope {
	case provider.ScopeRepo:
		if repo == "" {
			return "", fmt.Errorf("%w: repository name required for repo scope", ErrInvalidTargetURL)
		}
		endpoint = fmt.Sprintf("%s/repos/%s/%s/actions/runners/registration-token", c.baseURL, owner, repo)
	case provider.ScopeOrg:
		endpoint = fmt.Sprintf("%s/orgs/%s/actions/runners/registration-token", c.baseURL, owner)
	case provider.ScopeGlobal:
		endpoint = fmt.Sprintf("%s/enterprises/%s/actions/runners/registration-token", c.baseURL, owner)
	default:
		return "", fmt.Errorf("unsupported registration scope: %q", scope)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+authToken)
	c.setCommonHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("requesting runner registration token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("failed to get runner registration token (status %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var tokenResp struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return "", fmt.Errorf("decoding registration token response: %w", err)
	}
	if tokenResp.Token == "" {
		return "", errors.New("empty registration token received from GitHub API")
	}
	return tokenResp.Token, nil
}

// runnersEndpoint returns the registered-runners collection endpoint for the
// scope, shared by ListRunners and DeregisterRunner (docs/19 §2.2, docs/20 §4.3).
func runnersEndpoint(baseURL string, scope provider.RegistrationScope, owner, repo string) (string, error) {
	switch scope {
	case provider.ScopeRepo:
		if repo == "" {
			return "", fmt.Errorf("%w: repository name required for repo scope", ErrInvalidTargetURL)
		}
		return fmt.Sprintf("%s/repos/%s/%s/actions/runners", baseURL, owner, repo), nil
	case provider.ScopeOrg:
		return fmt.Sprintf("%s/orgs/%s/actions/runners", baseURL, owner), nil
	case provider.ScopeGlobal:
		return fmt.Sprintf("%s/enterprises/%s/actions/runners", baseURL, owner), nil
	default:
		return "", fmt.Errorf("unsupported registration scope: %q", scope)
	}
}

// ListRunners implements provider.RunnerLister (docs/19 §2.2): returns the registered
// runners and their busy/online state for the target, following the same scope-based
// endpoints as the registration flow and reusing its token resolution.
func (c *Client) ListRunners(ctx context.Context, scope provider.RegistrationScope, targetURL string) ([]provider.RemoteRunnerStatus, error) {
	owner, repo, err := parseTargetURL(targetURL)
	if err != nil {
		return nil, err
	}

	authToken, err := c.getAuthBearerToken(ctx, owner, repo)
	if err != nil {
		return nil, err
	}

	endpoint, err := runnersEndpoint(c.baseURL, scope, owner, repo)
	if err != nil {
		return nil, err
	}

	const perPage = 100
	// maxListPages bounds pagination as a loop guard against API misbehaviour;
	// 50 pages × 100 runners is far beyond any realistic supervisor-managed fleet.
	const maxListPages = 50

	var all []provider.RemoteRunnerStatus
	for page := 1; page <= maxListPages; page++ {
		listURL := fmt.Sprintf("%s?per_page=%d&page=%d", endpoint, perPage, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+authToken)
		c.setCommonHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("listing registered runners: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return nil, fmt.Errorf("failed to list registered runners (status %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}

		var listResp struct {
			TotalCount int `json:"total_count"`
			Runners    []struct {
				ID     int64  `json:"id"`
				Name   string `json:"name"`
				Busy   bool   `json:"busy"`
				Status string `json:"status"`
			} `json:"runners"`
		}
		err = json.NewDecoder(resp.Body).Decode(&listResp)
		closeErr := resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("decoding runners list response: %w", err)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("closing runners list response: %w", closeErr)
		}

		for _, r := range listResp.Runners {
			all = append(all, provider.RemoteRunnerStatus{
				ID:     r.ID,
				Name:   r.Name,
				Busy:   r.Busy,
				Online: r.Status == "online",
			})
		}

		// Stop at a short page; the API never pads trailing pages.
		if len(listResp.Runners) < perPage {
			break
		}
	}
	return all, nil
}

// runnerJobEndpoints returns the workflow-run listing and the per-run jobs
// listing for the scope. The GitHub API has no recent-jobs-per-runner
// endpoint, so the runner's jobs are found by scanning the newest workflow
// runs and matching each run's jobs on runner_id. Enterprise runners expose
// no runs listing here, so global scope is unsupported and callers fail open.
func runnerJobEndpoints(baseURL string, scope provider.RegistrationScope, owner, repo string) (runs string, jobs func(runID int64) string, err error) {
	switch scope {
	case provider.ScopeRepo:
		if repo == "" {
			return "", nil, fmt.Errorf("%w: repository name required for repo scope", ErrInvalidTargetURL)
		}
		runs = fmt.Sprintf("%s/repos/%s/%s/actions/runs", baseURL, owner, repo)
		jobs = func(runID int64) string {
			return fmt.Sprintf("%s/repos/%s/%s/actions/runs/%d/jobs", baseURL, owner, repo, runID)
		}
		return runs, jobs, nil
	case provider.ScopeOrg:
		runs = fmt.Sprintf("%s/orgs/%s/actions/runs", baseURL, owner)
		jobs = func(runID int64) string {
			return fmt.Sprintf("%s/orgs/%s/actions/runs/%d/jobs", baseURL, owner, runID)
		}
		return runs, jobs, nil
	case provider.ScopeGlobal:
		return "", nil, fmt.Errorf("recent jobs for enterprise runners are not exposed by the GitHub API")
	default:
		return "", nil, fmt.Errorf("unsupported registration scope: %q", scope)
	}
}

// RunnerLatestJobs implements provider.RunnerJobsLister (docs/21 section 5.3):
// returns the forge's most recent jobs for the runner, newest first, keyed by
// the scope-specific runner id carried by the ListRunners listing. The GitHub
// API has no recent-jobs-per-runner endpoint, so the runner's jobs are
// collected by scanning the newest workflow runs and matching each run's jobs
// on runner_id. Conclusions may be empty for jobs that have not concluded;
// completed_at uses the standard GitHub timestamp format.
func (c *Client) RunnerLatestJobs(ctx context.Context, scope provider.RegistrationScope, targetURL string, runnerID int64) ([]provider.RunnerJob, error) {
	if runnerID <= 0 {
		return nil, fmt.Errorf("runner id required to list runner jobs")
	}
	owner, repo, err := parseTargetURL(targetURL)
	if err != nil {
		return nil, err
	}

	authToken, err := c.getAuthBearerToken(ctx, owner, repo)
	if err != nil {
		return nil, err
	}

	runsEndpoint, jobsEndpoint, err := runnerJobEndpoints(c.baseURL, scope, owner, repo)
	if err != nil {
		return nil, err
	}

	fetchJSON := func(url string, out any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+authToken)
		c.setCommonHeaders(req)
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("listing %s: %w", url, err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			return fmt.Errorf("failed to list (status %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return fmt.Errorf("decoding response: %w", err)
		}
		return nil
	}

	// The newest runs come first from the API; scanning a bounded window is
	// enough to find the job that just finished, and keeps enrichment well
	// inside its deadline.
	var runsResp struct {
		WorkflowRuns []struct {
			ID int64 `json:"id"`
		} `json:"workflow_runs"`
	}
	if err := fetchJSON(runsEndpoint+"?per_page=10", &runsResp); err != nil {
		return nil, err
	}

	const (
		maxRunsScanned  = 5
		maxJobsReturned = 3
	)
	var jobs []provider.RunnerJob
	for i, run := range runsResp.WorkflowRuns {
		if i >= maxRunsScanned || len(jobs) >= maxJobsReturned {
			break
		}
		var jobsResp struct {
			Jobs []struct {
				ID          int64  `json:"id"`
				RunnerID    int64  `json:"runner_id"`
				Conclusion  string `json:"conclusion"`
				CompletedAt string `json:"completed_at"`
			} `json:"jobs"`
		}
		if err := fetchJSON(jobsEndpoint(run.ID)+"?per_page=100", &jobsResp); err != nil {
			return nil, err
		}
		for _, j := range jobsResp.Jobs {
			if j.RunnerID != runnerID {
				continue
			}
			job := provider.RunnerJob{ID: j.ID, Conclusion: j.Conclusion}
			if j.CompletedAt != "" {
				if t, err := time.Parse(time.RFC3339, j.CompletedAt); err == nil {
					job.CompletedAt = t
				}
			}
			jobs = append(jobs, job)
		}
	}
	sort.Slice(jobs, func(a, b int) bool {
		return jobs[a].CompletedAt.Unix() > jobs[b].CompletedAt.Unix()
	})
	return jobs, nil
}

// DeregisterRunner implements provider.RunnerDeregistrar (docs/20 §4.3): removes a
// registered runner from the forge by name. The runner id is resolved via the
// scope's runners listing, then deleted with the same credential the
// registration flow already uses. A name absent from the listing and a 404 on
// delete both count as success — the ghost sweep re-runs every cycle and must
// tolerate a forge that removed the registration concurrently.
//
// Errors that no retry can fix wrap provider.ErrDeregistrationImpossible: an
// unusable target URL or scope, an App that is not installed for the target, and
// a 404 on the runners listing (the target is gone or hidden from the
// credential). Anything else, 401 and 403 included, may be fixed later.
func (c *Client) DeregisterRunner(ctx context.Context, scope provider.RegistrationScope, targetURL, runnerName string) error {
	// A registration that no longer exists needs no deregistration.
	if err := c.DeregisterIdleRunner(ctx, scope, targetURL, runnerName); !errors.Is(err, provider.ErrRunnerNotRegistered) {
		return err
	}
	return nil
}

// DeregisterIdleRunner implements provider.IdleRunnerDeregistrar: GitHub
// refuses to delete the registration of a runner that is running a job.
func (c *Client) DeregisterIdleRunner(ctx context.Context, scope provider.RegistrationScope, targetURL, runnerName string) error {
	owner, repo, err := parseTargetURL(targetURL)
	if err != nil {
		return fmt.Errorf("%w: %w", provider.ErrDeregistrationImpossible, err)
	}

	authToken, err := c.getAuthBearerToken(ctx, owner, repo)
	if errors.Is(err, ErrInstallationNotFound) {
		return fmt.Errorf("%w: %w", provider.ErrDeregistrationImpossible, err)
	}
	if err != nil {
		return err
	}

	endpoint, err := runnersEndpoint(c.baseURL, scope, owner, repo)
	if err != nil {
		return fmt.Errorf("%w: %w", provider.ErrDeregistrationImpossible, err)
	}

	const perPage = 100
	// maxListPages bounds pagination as a loop guard against API misbehaviour;
	// 50 pages × 100 runners is far beyond any realistic supervisor-managed fleet.
	const maxListPages = 50

	var runnerID int64
	found := false
	for page := 1; page <= maxListPages && !found; page++ {
		listURL := fmt.Sprintf("%s?per_page=%d&page=%d", endpoint, perPage, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+authToken)
		c.setCommonHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("listing registered runners to resolve %q: %w", runnerName, err)
		}
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			listErr := fmt.Errorf("failed to list registered runners (status %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
			if resp.StatusCode == http.StatusNotFound {
				return fmt.Errorf("%w: %w", provider.ErrDeregistrationImpossible, listErr)
			}
			return listErr
		}

		var listResp struct {
			Runners []struct {
				ID   int64  `json:"id"`
				Name string `json:"name"`
			} `json:"runners"`
		}
		err = json.NewDecoder(resp.Body).Decode(&listResp)
		closeErr := resp.Body.Close()
		if err != nil {
			return fmt.Errorf("decoding runners list response: %w", err)
		}
		if closeErr != nil {
			return fmt.Errorf("closing runners list response: %w", closeErr)
		}

		for _, r := range listResp.Runners {
			if r.Name == runnerName {
				runnerID = r.ID
				found = true
				break
			}
		}

		// Stop at a short page; the API never pads trailing pages.
		if len(listResp.Runners) < perPage {
			break
		}
	}
	if !found {
		return provider.ErrRunnerNotRegistered
	}

	deleteURL := fmt.Sprintf("%s/%d", endpoint, runnerID)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, deleteURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+authToken)
	c.setCommonHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("deleting registered runner %q: %w", runnerName, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil
	case http.StatusNotFound:
		return provider.ErrRunnerNotRegistered
	default:
		bodyText := strings.TrimSpace(string(body))
		// GitHub refuses to delete a runner that is mid-job with a 422 and a
		// distinctive message (RUN-182): surface it as a typed error so idle
		// drains can veto the termination instead of killing a busy runner.
		if resp.StatusCode == http.StatusUnprocessableEntity && strings.Contains(bodyText, "currently running a job") {
			return fmt.Errorf("failed to delete registered runner %q (status %d): %s: %w", runnerName, resp.StatusCode, bodyText, provider.ErrRunnerBusy)
		}
		return fmt.Errorf("failed to delete registered runner %q (status %d): %s", runnerName, resp.StatusCode, bodyText)
	}
}

// GetRenovateToken returns an installation access token (for Apps) or the PAT directly.
func (c *Client) GetRenovateToken(ctx context.Context, targetURL string) (string, error) {
	if c.authMethod == provider.AuthMethodPAT {
		return c.pat, nil
	}

	owner, repo, err := parseTargetURL(targetURL)
	if err != nil {
		return "", err
	}
	return c.getInstallationToken(ctx, owner, repo)
}

func (c *Client) getAuthBearerToken(ctx context.Context, owner, repo string) (string, error) {
	if c.authMethod == provider.AuthMethodPAT {
		return c.pat, nil
	}
	return c.getInstallationToken(ctx, owner, repo)
}

func (c *Client) getInstallationToken(ctx context.Context, owner, repo string) (string, error) {
	cacheKey := owner + "/" + repo

	c.mu.Lock()
	if cached, ok := c.tokenCache[cacheKey]; ok && time.Now().Before(cached.expiresAt) {
		c.mu.Unlock()
		return cached.token, nil
	}
	c.mu.Unlock()

	installationID, err := c.findInstallationID(ctx, owner, repo)
	if err != nil {
		return "", err
	}

	jwt, err := GenerateAppJWT(c.appID, c.privateKey, time.Now())
	if err != nil {
		return "", err
	}

	url := fmt.Sprintf("%s/app/installations/%d/access_tokens", c.baseURL, installationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewBufferString("{}"))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	c.setCommonHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("requesting installation access token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("failed to create installation token (status %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var res struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", fmt.Errorf("decoding installation token response: %w", err)
	}

	c.mu.Lock()
	// Cache until 2 minutes before actual expiry
	c.tokenCache[cacheKey] = cachedToken{
		token:     res.Token,
		expiresAt: res.ExpiresAt.Add(-2 * time.Minute),
	}
	c.mu.Unlock()

	return res.Token, nil
}

func (c *Client) getInstallationTokenByID(ctx context.Context, installationID int64) (string, error) {
	jwt, err := GenerateAppJWT(c.appID, c.privateKey, time.Now())
	if err != nil {
		return "", err
	}

	endpoint := fmt.Sprintf("%s/app/installations/%d/access_tokens", c.baseURL, installationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewBufferString("{}"))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	c.setCommonHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("requesting installation access token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("failed to create installation token (status %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var res struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", err
	}
	return res.Token, nil
}

var _ provider.AppMetadataProvider = (*Client)(nil)
var (
	_ provider.RunnerDeregistrar     = (*Client)(nil)
	_ provider.IdleRunnerDeregistrar = (*Client)(nil)
)

// GetAppMetadata returns the app's install URL and active installations list.
func (c *Client) GetAppMetadata(ctx context.Context) (string, []provider.AppInstallation, error) {
	if c.authMethod != provider.AuthMethodGitHubApp {
		return "", nil, nil
	}

	c.mu.Lock()
	slug := c.appSlug
	c.mu.Unlock()

	jwt, err := GenerateAppJWT(c.appID, c.privateKey, time.Now())
	if err != nil {
		return "", nil, fmt.Errorf("generating app JWT: %w", err)
	}

	if slug == "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/app", nil)
		if err != nil {
			return "", nil, err
		}
		req.Header.Set("Authorization", "Bearer "+jwt)
		c.setCommonHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return "", nil, fmt.Errorf("fetching app metadata: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode == http.StatusOK {
			var appData struct {
				Slug    string `json:"slug"`
				HTMLURL string `json:"html_url"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&appData); err == nil {
				slug = appData.Slug
				c.mu.Lock()
				c.appSlug = appData.Slug
				c.appHTMLURL = appData.HTMLURL
				c.mu.Unlock()
			}
		}
	}

	installURL := ""
	if slug != "" {
		webBase := "https://github.com"
		if !strings.Contains(c.baseURL, "api.github.com") {
			webBase = strings.TrimSuffix(c.baseURL, "/api/v3")
		}
		installURL = fmt.Sprintf("%s/apps/%s/installations/new", webBase, slug)
	}

	var rawInstallations []struct {
		ID                  int64  `json:"id"`
		HTMLURL             string `json:"html_url"`
		RepositorySelection string `json:"repository_selection"`
		Account             struct {
			Login   string `json:"login"`
			Type    string `json:"type"`
			HTMLURL string `json:"html_url"`
		} `json:"account"`
	}

	for page := 1; page <= 50; page++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/app/installations?per_page=100&page=%d", c.baseURL, page), nil)
		if err != nil {
			return installURL, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+jwt)
		c.setCommonHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return installURL, nil, fmt.Errorf("listing app installations: %w", err)
		}

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return installURL, nil, fmt.Errorf("listing app installations (status %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}

		var pageInsts []struct {
			ID                  int64  `json:"id"`
			HTMLURL             string `json:"html_url"`
			RepositorySelection string `json:"repository_selection"`
			Account             struct {
				Login   string `json:"login"`
				Type    string `json:"type"`
				HTMLURL string `json:"html_url"`
			} `json:"account"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&pageInsts)
		_ = resp.Body.Close()
		if decodeErr != nil {
			return installURL, nil, fmt.Errorf("decoding installations: %w", decodeErr)
		}

		rawInstallations = append(rawInstallations, pageInsts...)
		if len(pageInsts) < 100 {
			break
		}
	}

	installations := make([]provider.AppInstallation, 0, len(rawInstallations))
	for _, inst := range rawInstallations {
		htmlURL := inst.HTMLURL
		if htmlURL == "" {
			if inst.Account.Type == "Organization" {
				htmlURL = fmt.Sprintf("https://github.com/organizations/%s/settings/installations/%d", inst.Account.Login, inst.ID)
			} else {
				htmlURL = fmt.Sprintf("https://github.com/settings/installations/%d", inst.ID)
			}
		}
		installations = append(installations, provider.AppInstallation{
			ID:                  inst.ID,
			AccountLogin:        inst.Account.Login,
			AccountType:         inst.Account.Type,
			HTMLURL:             htmlURL,
			RepositorySelection: inst.RepositorySelection,
		})
	}

	return installURL, installations, nil
}

// DiscoverOrganizations queries organizations accessible to the configured credentials.
func (c *Client) DiscoverOrganizations(ctx context.Context) ([]provider.DiscoveredTarget, error) {
	if c.authMethod == provider.AuthMethodGitHubApp {
		jwt, err := GenerateAppJWT(c.appID, c.privateKey, time.Now())
		if err != nil {
			return nil, fmt.Errorf("generating app JWT: %w", err)
		}

		var targets []provider.DiscoveredTarget
		seen := make(map[string]bool)

		for page := 1; page <= 50; page++ {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/app/installations?per_page=100&page=%d", c.baseURL, page), nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Authorization", "Bearer "+jwt)
			c.setCommonHeaders(req)

			resp, err := c.httpClient.Do(req)
			if err != nil {
				return nil, fmt.Errorf("listing app installations: %w", err)
			}

			if resp.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				return nil, fmt.Errorf("listing app installations (status %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
			}

			var installations []struct {
				ID      int64 `json:"id"`
				Account struct {
					Login       string `json:"login"`
					HTMLURL     string `json:"html_url"`
					AvatarURL   string `json:"avatar_url"`
					Type        string `json:"type"`
					Description string `json:"description"`
				} `json:"account"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&installations); err != nil {
				_ = resp.Body.Close()
				return nil, fmt.Errorf("decoding installations: %w", err)
			}
			_ = resp.Body.Close()

			for _, inst := range installations {
				if seen[inst.Account.Login] {
					continue
				}
				seen[inst.Account.Login] = true

				htmlURL := inst.Account.HTMLURL
				if htmlURL == "" {
					htmlURL = "https://github.com/" + inst.Account.Login
				}
				targets = append(targets, provider.DiscoveredTarget{
					Name:        inst.Account.Login,
					FullName:    inst.Account.Login,
					HTMLURL:     htmlURL,
					Description: inst.Account.Description,
					AvatarURL:   inst.Account.AvatarURL,
				})
			}

			if len(installations) < 100 {
				break
			}
		}

		return targets, nil
	}

	// PAT mode
	var targets []provider.DiscoveredTarget
	seen := make(map[string]bool)

	for page := 1; page <= 50; page++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/user/orgs?per_page=100&page=%d", c.baseURL, page), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.pat)
		c.setCommonHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("listing user orgs: %w", err)
		}

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return nil, fmt.Errorf("listing user orgs (status %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}

		var orgs []struct {
			Login       string `json:"login"`
			Description string `json:"description"`
			AvatarURL   string `json:"avatar_url"`
			HTMLURL     string `json:"html_url"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&orgs); err != nil {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("decoding user orgs: %w", err)
		}
		_ = resp.Body.Close()

		for _, o := range orgs {
			if seen[o.Login] {
				continue
			}
			seen[o.Login] = true

			htmlURL := o.HTMLURL
			if htmlURL == "" {
				htmlURL = "https://github.com/" + o.Login
			}
			targets = append(targets, provider.DiscoveredTarget{
				Name:        o.Login,
				FullName:    o.Login,
				HTMLURL:     htmlURL,
				Description: o.Description,
				AvatarURL:   o.AvatarURL,
			})
		}

		if len(orgs) < 100 {
			break
		}
	}

	return targets, nil
}

// DiscoverRepositories queries repositories accessible to the configured credentials.
func (c *Client) DiscoverRepositories(ctx context.Context) ([]provider.DiscoveredTarget, error) {
	if c.authMethod == provider.AuthMethodGitHubApp {
		jwt, err := GenerateAppJWT(c.appID, c.privateKey, time.Now())
		if err != nil {
			return nil, fmt.Errorf("generating app JWT: %w", err)
		}

		var installations []struct {
			ID int64 `json:"id"`
		}
		for page := 1; page <= 50; page++ {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/app/installations?per_page=100&page=%d", c.baseURL, page), nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Authorization", "Bearer "+jwt)
			c.setCommonHeaders(req)

			resp, err := c.httpClient.Do(req)
			if err != nil {
				return nil, fmt.Errorf("listing app installations: %w", err)
			}

			if resp.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				return nil, fmt.Errorf("listing app installations (status %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
			}

			var pageInsts []struct {
				ID int64 `json:"id"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&pageInsts); err != nil {
				_ = resp.Body.Close()
				return nil, fmt.Errorf("decoding installations: %w", err)
			}
			_ = resp.Body.Close()

			installations = append(installations, pageInsts...)
			if len(pageInsts) < 100 {
				break
			}
		}

		var targets []provider.DiscoveredTarget
		seen := make(map[string]bool)
		for _, inst := range installations {
			tok, err := c.getInstallationTokenByID(ctx, inst.ID)
			if err != nil {
				continue
			}

			for repoPage := 1; repoPage <= 50; repoPage++ {
				reposReq, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/installation/repositories?per_page=100&page=%d", c.baseURL, repoPage), nil)
				if err != nil {
					break
				}
				reposReq.Header.Set("Authorization", "Bearer "+tok)
				c.setCommonHeaders(reposReq)

				reposResp, err := c.httpClient.Do(reposReq)
				if err != nil {
					break
				}

				if reposResp.StatusCode != http.StatusOK {
					_ = reposResp.Body.Close()
					break
				}

				var reposData struct {
					Repositories []struct {
						Name        string `json:"name"`
						FullName    string `json:"full_name"`
						HTMLURL     string `json:"html_url"`
						Description string `json:"description"`
						Private     bool   `json:"private"`
						Owner       struct {
							AvatarURL string `json:"avatar_url"`
						} `json:"owner"`
					} `json:"repositories"`
				}
				_ = json.NewDecoder(reposResp.Body).Decode(&reposData)
				_ = reposResp.Body.Close()

				for _, r := range reposData.Repositories {
					if seen[r.HTMLURL] {
						continue
					}
					seen[r.HTMLURL] = true
					targets = append(targets, provider.DiscoveredTarget{
						Name:        r.Name,
						FullName:    r.FullName,
						HTMLURL:     r.HTMLURL,
						Description: r.Description,
						IsPrivate:   r.Private,
						AvatarURL:   r.Owner.AvatarURL,
					})
				}

				if len(reposData.Repositories) < 100 {
					break
				}
			}
		}
		return targets, nil
	}

	// PAT mode
	var targets []provider.DiscoveredTarget
	seen := make(map[string]bool)

	for page := 1; page <= 50; page++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/user/repos?per_page=100&sort=updated&page=%d", c.baseURL, page), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.pat)
		c.setCommonHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("listing user repos: %w", err)
		}

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return nil, fmt.Errorf("listing user repos (status %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}

		var repos []struct {
			Name        string `json:"name"`
			FullName    string `json:"full_name"`
			HTMLURL     string `json:"html_url"`
			Description string `json:"description"`
			Private     bool   `json:"private"`
			Owner       struct {
				AvatarURL string `json:"avatar_url"`
			} `json:"owner"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&repos); err != nil {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("decoding user repos: %w", err)
		}
		_ = resp.Body.Close()

		for _, r := range repos {
			if seen[r.HTMLURL] {
				continue
			}
			seen[r.HTMLURL] = true
			targets = append(targets, provider.DiscoveredTarget{
				Name:        r.Name,
				FullName:    r.FullName,
				HTMLURL:     r.HTMLURL,
				Description: r.Description,
				IsPrivate:   r.Private,
				AvatarURL:   r.Owner.AvatarURL,
			})
		}

		if len(repos) < 100 {
			break
		}
	}

	return targets, nil
}

func (c *Client) findInstallationID(ctx context.Context, owner, repo string) (int64, error) {
	jwt, err := GenerateAppJWT(c.appID, c.privateKey, time.Now())
	if err != nil {
		return 0, err
	}

	// Try the repository (if any), then the organization, then the user. Only a
	// 404 means "not installed here" and moves on; any other failure is
	// returned as is, so a transient error never reads as a missing
	// installation.
	var endpoints []string
	if repo != "" {
		endpoints = append(endpoints, fmt.Sprintf("%s/repos/%s/%s/installation", c.baseURL, owner, repo))
	}
	endpoints = append(endpoints,
		fmt.Sprintf("%s/orgs/%s/installation", c.baseURL, owner),
		fmt.Sprintf("%s/users/%s/installation", c.baseURL, owner),
	)

	for _, endpoint := range endpoints {
		id, err := c.queryInstallationEndpoint(ctx, jwt, endpoint)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, errNoInstallationAtEndpoint) {
			return 0, fmt.Errorf("looking up github app installation for target %s/%s: %w", owner, repo, err)
		}
	}

	return 0, fmt.Errorf("%w for target %s/%s", ErrInstallationNotFound, owner, repo)
}

func (c *Client) queryInstallationEndpoint(ctx context.Context, jwt, url string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	c.setCommonHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return 0, errNoInstallationAtEndpoint
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return 0, fmt.Errorf("GET %s (status %d): %s", req.URL.Path, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var res struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return 0, err
	}
	if res.ID <= 0 {
		return 0, errors.New("empty or invalid installation id")
	}
	return res.ID, nil
}

func (c *Client) setCommonHeaders(req *http.Request) {
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", GitHubAPIVersion)
	req.Header.Set("User-Agent", "runnero-supervisor")
}

func parseTargetURL(rawURL string) (owner, repo string, err error) {
	clean := strings.TrimSpace(rawURL)
	clean = strings.TrimSuffix(clean, ".git")
	clean = strings.TrimSuffix(clean, "/")

	// Handle git@github.com:owner/repo
	if strings.HasPrefix(clean, "git@") {
		parts := strings.Split(clean, ":")
		if len(parts) == 2 {
			subParts := strings.Split(parts[1], "/")
			if len(subParts) >= 2 {
				return subParts[0], subParts[1], nil
			}
			if len(subParts) == 1 {
				return subParts[0], "", nil
			}
		}
	}

	parsed, err := url.Parse(clean)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", ErrInvalidTargetURL, err)
	}

	pathParts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(pathParts) == 0 || pathParts[0] == "" {
		return "", "", ErrInvalidTargetURL
	}

	owner = pathParts[0]
	if len(pathParts) > 1 {
		repo = pathParts[1]
	}
	return owner, repo, nil
}

// baseURLOverride derives a base-URL override from the GITHUB_BASE_URL
// environment variable (E2E stacks against a mock provider, GitHub Enterprise
// appliances). Empty keeps DefaultBaseURL (api.github.com).
func baseURLOverride() []ClientOption {
	if raw := strings.TrimSpace(os.Getenv("GITHUB_BASE_URL")); raw != "" {
		return []ClientOption{WithBaseURL(raw)}
	}
	return nil
}

func init() {
	provider.DefaultRegistry.Register(provider.AuthMethodGitHubApp, func(ctx context.Context, profile db.DecryptedAuthProfile) (provider.GitProvider, error) {
		if !profile.AppID.Valid || profile.AppID.Int64 <= 0 {
			return nil, fmt.Errorf("%w: app_id is required for github_app", provider.ErrMissingCredentials)
		}
		if profile.PrivateKey == "" {
			return nil, fmt.Errorf("%w: private_key is required for github_app", provider.ErrMissingCredentials)
		}
		return NewAppProvider(profile.AppID.Int64, profile.PrivateKey, baseURLOverride()...)
	})

	provider.DefaultRegistry.Register(provider.AuthMethodPAT, func(ctx context.Context, profile db.DecryptedAuthProfile) (provider.GitProvider, error) {
		if profile.Token == "" {
			return nil, fmt.Errorf("%w: token is required for pat auth", provider.ErrMissingCredentials)
		}
		return NewPATProvider(profile.Token, baseURLOverride()...)
	})
}
