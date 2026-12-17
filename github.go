package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"

	"github.com/actions/scaleset"
)

// gitHub combines the scale set SDK with REST runner-group visibility checks.
type gitHub struct {
	*scaleset.Client
	jwt            scaleset.JWTProvider
	apiURL         string
	org            string
	installationID int64
	http           *http.Client
}

// newGitHub reads the App's key and builds a client. The key stays in memory.
func newGitHub(c *Config) (*gitHub, error) {
	return newGitHubWithHTTP(c, scaleset.NewHTTPClient(scaleset.HTTPClientConfig{}))
}

// httpsOnly guards every outgoing request, including redirects and the
// separate Actions service URLs returned by GitHub.
type httpsOnly struct{ http.RoundTripper }

func (h httpsOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		return nil, errors.New("refusing a non-HTTPS GitHub request")
	}
	return h.RoundTripper.RoundTrip(req)
}

func newGitHubWithHTTP(c *Config, base *http.Client) (*gitHub, error) {
	signer, err := readPrivateKey(c.App.PrivateKeyPath)
	if err != nil {
		return nil, err
	}
	httpClient := *base
	transport := base.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	httpClient.Transport = httpsOnly{transport}
	jwt := &scaleset.SignerJWTProvider{ClientID: c.App.ClientID, Signer: signer}
	client, err := scaleset.NewClientWithJWTProvider(scaleset.ClientWithJWTProviderConfig{
		GitHubConfigURL: c.URL,
		InstallationID:  c.App.InstallationID,
		SystemInfo:      scaleset.SystemInfo{System: "runner-bcvk"},
	}, jwt, scaleset.WithHTTPClient(&httpClient))
	if err != nil {
		return nil, fmt.Errorf("creating the GitHub client: %w", err)
	}
	u, _ := url.Parse(c.URL) // validated by parseConfig
	return &gitHub{
		Client:         client,
		jwt:            jwt,
		apiURL:         apiURL(u),
		org:            c.org,
		installationID: c.App.InstallationID,
		http:           &httpClient,
	}, nil
}

// readPrivateKey reads a PEM RSA key, in PKCS #1 as GitHub hands it out or
// PKCS #8. Errors name the file, never its content.
func readPrivateKey(path string) (crypto.Signer, error) {
	// Check the opened file itself before reading it. Nonblocking open
	// lets us reject special files such as FIFOs without hanging startup.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("reading the App's private key: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("checking the App's private key: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s: the App's private key must be a regular file with no group or other permissions", path)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("reading the App's private key: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%s: no PEM block in the App's private key", path)
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: the App's private key is neither PKCS #1 nor PKCS #8 RSA", path)
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("%s: the App's private key cannot sign", path)
	}
	return signer, nil
}

// apiURL is GitHub's REST API for a configuration URL, as scaleset derives it.
func apiURL(u *url.URL) string {
	host := strings.ToLower(u.Host)
	switch {
	case host == "github.com" || host == "www.github.com":
		return "https://api.github.com"
	case strings.HasSuffix(host, ".ghe.com"):
		return "https://api." + host
	default:
		return u.Scheme + "://" + u.Host + "/api/v3"
	}
}

// RunnerGroup takes the ID from the Actions service, which the scale set API
// expects, and the visibility from the REST API, which only it reports.
func (g *gitHub) RunnerGroup(ctx context.Context, name string) (int, bool, error) {
	group, err := g.GetRunnerGroupByName(ctx, name)
	if err != nil {
		return 0, false, fmt.Errorf("looking up runner group %q: %w", name, err)
	}
	allowsPublic, err := g.RunnerGroupAllowsPublic(ctx, group.ID)
	if err != nil {
		return 0, false, fmt.Errorf("checking runner group %q: %w", name, err)
	}
	return group.ID, allowsPublic, nil
}

// RunnerGroupAllowsPublic reports whether public repositories may use the organization
// runner group, true if GitHub leaves the field out.
func (g *gitHub) RunnerGroupAllowsPublic(ctx context.Context, id int) (bool, error) {
	if id <= 0 {
		return false, fmt.Errorf("invalid runner group ID %d", id)
	}
	token, err := g.installationToken(ctx)
	if err != nil {
		return false, err
	}
	var group struct {
		ID                       int   `json:"id"`
		AllowsPublicRepositories *bool `json:"allows_public_repositories"`
	}
	path := fmt.Sprintf("/orgs/%s/actions/runner-groups/%d", url.PathEscape(g.org), id)
	if err := g.do(ctx, http.MethodGet, path, "token "+token, nil, http.StatusOK, &group); err != nil {
		return false, err
	}
	if group.ID != id {
		return false, fmt.Errorf("expected runner group ID %d, got %d", id, group.ID)
	}
	return group.AllowsPublicRepositories == nil || *group.AllowsPublicRepositories, nil
}

// installationToken asks for a token that can only read the organization's
// self-hosted runners.
func (g *gitHub) installationToken(ctx context.Context) (string, error) {
	jwt, err := g.jwt.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("signing the App's JWT: %w", err)
	}
	body := []byte(`{"permissions": {"organization_self_hosted_runners": "read"}}`)
	var resp struct {
		Token string `json:"token"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", g.installationID)
	if err := g.do(ctx, http.MethodPost, path, "Bearer "+jwt, body, http.StatusCreated, &resp); err != nil {
		return "", fmt.Errorf("getting an installation token: %w", err)
	}
	if resp.Token == "" {
		return "", errors.New("getting an installation token: the response has none")
	}
	return resp.Token, nil
}

// do makes a REST request. Errors carry the method, path and status only.
func (g *gitHub) do(ctx context.Context, method, path, auth string, body []byte, want int, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, g.apiURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", auth)
	resp, err := g.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		return fmt.Errorf("%s %s: %s", method, path, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s %s: decoding the response: %w", method, path, err)
	}
	return nil
}
