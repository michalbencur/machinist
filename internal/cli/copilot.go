package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// copilotTokenWarnBefore is how soon before a token's expiry a step warns.
const copilotTokenWarnBefore = 7 * 24 * time.Hour

// copilotAPIBase is the REST API root for a GitHub host. Tests replace it.
var copilotAPIBase = func(host string) string {
	switch {
	case host == "github.com":
		return "https://api.github.com"
	case strings.HasSuffix(host, ".ghe.com"):
		// GitHub Enterprise Cloud with data residency.
		return "https://api." + host
	default:
		return "https://" + host + "/api/v3"
	}
}

// copilotHost is the GitHub host Copilot signs in to: COPILOT_GH_HOST, then
// GH_HOST, then github.com. Copilot accepts a scheme on it; the API URL needs
// the bare host.
func copilotHost(getenv func(string) string) string {
	host := strings.TrimSpace(getenv("COPILOT_GH_HOST"))
	if host == "" {
		host = strings.TrimSpace(getenv("GH_HOST"))
	}
	host = strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
	host = strings.TrimRight(host, "/")
	if host == "" {
		return "github.com"
	}
	return host
}

// checkCopilotToken confirms the host accepts COPILOT_GITHUB_TOKEN before
// Copilot starts. A token the host rejects does not stop Copilot: it signs in
// with the next credential it finds, and in a step that is the run's
// GH_TOKEN. So any answer but success fails the step. It warns on stderr when
// the token expires soon.
func checkCopilotToken(ctx context.Context, stderr io.Writer, getenv func(string) string, now time.Time) error {
	token := strings.TrimSpace(getenv("COPILOT_GITHUB_TOKEN"))
	if token == "" {
		return errors.New("copilot: set COPILOT_GITHUB_TOKEN in the runner's env: to a fine-grained personal access token with the Copilot Requests permission (classic ghp_ tokens are not supported). Without it Copilot would try the run's GH_TOKEN, which is scoped to the repository and cannot make Copilot requests. Stored copilot login credentials are not used for headless runs")
	}
	host := copilotHost(getenv)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, copilotAPIBase(host)+"/user", nil)
	if err != nil {
		return fmt.Errorf("copilot: check COPILOT_GITHUB_TOKEN with %s: %w", host, err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/vnd.github+json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return fmt.Errorf("copilot: could not check COPILOT_GITHUB_TOKEN with %s, so Copilot is not started (it would fall back to the run's GH_TOKEN): %w", host, err)
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	switch {
	case response.StatusCode == http.StatusUnauthorized:
		hint := "it is expired, revoked, or was made on another host"
		if host == "github.com" {
			hint += "; for GitHub Enterprise Cloud with data residency set COPILOT_GH_HOST to the instance host"
		}
		return fmt.Errorf("copilot: %s rejected COPILOT_GITHUB_TOKEN (%s). Copilot is not started, because it would fall back to the run's GH_TOKEN", host, hint)
	case response.StatusCode != http.StatusOK:
		return fmt.Errorf("copilot: %s answered %s when checking COPILOT_GITHUB_TOKEN, so Copilot is not started (it would fall back to the run's GH_TOKEN)", host, response.Status)
	}
	// Fine-grained tokens report their expiry; tokens without one do not.
	if value := response.Header.Get("GitHub-Authentication-Token-Expiration"); value != "" {
		if expires, err := time.Parse("2006-01-02 15:04:05 MST", value); err == nil && expires.Sub(now) < copilotTokenWarnBefore {
			fmt.Fprintf(stderr, "machinist: warning: COPILOT_GITHUB_TOKEN expires %s; make a new one before then\n", expires.UTC().Format("2006-01-02 15:04 UTC"))
		}
	}
	return nil
}
