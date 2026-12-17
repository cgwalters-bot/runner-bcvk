package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGitHubStartup(t *testing.T) {
	if _, ok := os.LookupEnv("GITHUB_ACTIONS_FORCE_GHES"); ok {
		t.Setenv("GITHUB_ACTIONS_FORCE_GHES", "")
		if err := os.Unsetenv("GITHUB_ACTIONS_FORCE_GHES"); err != nil {
			t.Fatal(err)
		}
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "app.pem")
	keyType := strings.Join([]string{"RSA", "PRIVATE", "KEY"}, " ")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: keyType, Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatal(err)
	}
	admin, err := (&scaleset.SignerJWTProvider{ClientID: "fixture", Signer: key}).Token(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var plainRequests atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainRequests.Add(1)
		http.NotFound(w, r)
	}))
	defer plain.Close()
	tests := []struct {
		name, group, redirect, want    string
		configHost, apiHost, apiPrefix string
		publicEvent                    string
		wrongScaleSetGroup, create     bool
	}{
		{name: "hosted polling", configHost: "github.com", apiHost: "api.github.com", publicEvent: "JobAvailable"},
		{name: "GHES polling", configHost: "ghes.example.com:8443", apiHost: "ghes.example.com:8443", apiPrefix: "/api/v3", create: true, publicEvent: "JobAssigned"},
		{name: "job started after visibility change", publicEvent: "JobStarted"},
		{name: "job completed after visibility change", publicEvent: "JobCompleted"},
		{name: "statistics-only batch after visibility change", publicEvent: "statistics-only"},
		{name: "mismatched scale set group", wrongScaleSetGroup: true, want: "scale set cgwalters.bcvk-u1.large belongs to runner group 7, expected 37"},
		{name: "public", group: `{"id":37,"allows_public_repositories":true}`, want: "allows public repositories"},
		{name: "unknown visibility", group: `{"id":37}`, want: "allows public repositories"},
		{name: "wrong ID despite same name", group: `{"id":7,"name":"bcvk","allows_public_repositories":false}`, want: "expected runner group ID 37"},
		{name: "absent ID", want: "404 Not Found"},
		{name: "SDK token downgrade", redirect: "sdk", want: "refusing a non-HTTPS GitHub request"},
		{name: "REST token downgrade", redirect: "rest", want: "refusing a non-HTTPS GitHub request"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, timeout := context.WithTimeout(t.Context(), 10*time.Second)
			defer timeout()
			ctx, stop := context.WithCancel(ctx)
			defer stop()
			var polling *privacyPollingFixture
			if tt.want == "" {
				polling = &privacyPollingFixture{stop: stop, create: tt.create, publicEvent: tt.publicEvent}
			}
			actions := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/_apis/runtime/runnergroups/" && r.URL.Query().Get("groupName") == "bcvk" && strings.HasSuffix(r.Header.Get("Authorization"), " "+admin) {
					fmt.Fprint(w, `{"count":1,"value":[{"id":37,"name":"bcvk"}]}`)
					return
				}
				if tt.wrongScaleSetGroup {
					if r.Method == http.MethodGet && r.URL.Path == "/_apis/runtime/runnerscalesets" {
						fmt.Fprint(w, `{"count":1,"value":[{"id":9,"runnerGroupId":7}]}`)
						return
					}
					t.Errorf("unexpected Actions request: %s %s", r.Method, r.URL.Path)
				}
				if polling != nil {
					polling.serveActions(t, w, r)
					return
				}
				http.NotFound(w, r)
			}))
			defer actions.Close()
			configHost, apiHost, apiPrefix := tt.configHost, tt.apiHost, tt.apiPrefix
			if configHost == "" {
				configHost, apiHost, apiPrefix = "github.com", "api.github.com", ""
			}
			api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path, ok := strings.CutPrefix(r.URL.Path, apiPrefix)
				if !ok || r.Host != apiHost {
					t.Errorf("unexpected API host or path: %s%s", r.Host, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				methodPath := r.Method + " " + path
				auth := r.Header.Get("Authorization")
				switch methodPath {
				case "POST /app/installations/42/access_tokens":
					body, _ := io.ReadAll(r.Body)
					if !strings.HasPrefix(auth, "Bearer ") || strings.Count(auth, ".") != 2 {
						http.Error(w, "missing App JWT", http.StatusUnauthorized)
						return
					}
					client, token := "sdk", "registration-access"
					if bytes.Contains(body, []byte(`"organization_self_hosted_runners": "read"`)) {
						client, token = "rest", "read-access"
					}
					if tt.redirect == client {
						http.Redirect(w, r, plain.URL+"/token", http.StatusTemporaryRedirect)
						return
					}
					w.WriteHeader(http.StatusCreated)
					fmt.Fprintf(w, `{"token":%q}`, token)
				case "POST /orgs/example-org/actions/runners/registration-token":
					if auth != "Bearer registration-access" {
						http.Error(w, "bad access token", http.StatusUnauthorized)
						return
					}
					w.WriteHeader(http.StatusCreated)
					fmt.Fprint(w, `{"token":"registration"}`)
				case "POST /actions/runner-registration":
					if auth != "RemoteAuth registration" {
						http.Error(w, "bad registration token", http.StatusUnauthorized)
						return
					}
					fmt.Fprintf(w, `{"url":%q,"token":%q}`, actions.URL, admin)
				case "GET /orgs/example-org/actions/runner-groups/37":
					if auth != "token read-access" {
						http.Error(w, "bad read token", http.StatusUnauthorized)
						return
					}
					if polling != nil {
						public := polling.public.Load()
						if public {
							if polling.publicChecks.Add(1) == 2 && polling.closedFirst.Load() {
								// Become private after denying the first reconnect.
								polling.public.Store(false)
							}
						} else if polling.closedFirst.Load() {
							polling.privateAgain.Store(true)
						}
						fmt.Fprintf(w, `{"id":37,"name":"renamed","allows_public_repositories":%t}`, public)
						return
					}
					if tt.group == "" {
						if tt.wrongScaleSetGroup {
							fmt.Fprint(w, `{"id":37,"allows_public_repositories":false}`)
							return
						}
						http.NotFound(w, r)
						return
					}
					fmt.Fprint(w, tt.group)
				default:
					t.Errorf("unexpected request: %s", methodPath)
					http.NotFound(w, r)
				}
			}))
			defer api.Close()
			apiAddr := api.Listener.Addr().String()
			actionsAddr := actions.Listener.Addr().String()
			// Route only the expected GitHub API host to the TLS fixture. Keep
			// the original host and path visible to the handler.
			client := *api.Client()
			transport := client.Transport
			client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Host {
				case apiHost:
					r = r.Clone(r.Context())
					r.Host = r.URL.Host
					r.URL.Host = apiAddr
				case actionsAddr:
				default:
					t.Errorf("unexpected GitHub request host: %q", r.URL.Host)
					return nil, fmt.Errorf("unexpected host: %q", r.URL.Host)
				}
				return transport.RoundTrip(r)
			})
			m := validConfig()
			m["url"] = "https://" + configHost + "/example-org"
			m["app"].(map[string]any)["private_key_path"] = keyPath
			m["sizes"] = []string{"u1.large"}
			b, _ := json.Marshal(m)
			cfg, err := parseConfig(bytes.NewReader(b))
			if err != nil {
				t.Fatal(err)
			}
			if err := cfg.validateLauncher(); err != nil {
				t.Fatal(err)
			}
			svc, err := newGitHubWithHTTP(cfg, &client)
			if err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			l := &Launcher{cfg: cfg, svc: svc, log: slog.New(slog.NewTextHandler(&logs, nil))}
			err = l.Run(ctx)
			if polling != nil {
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(logs.String(), "polling started at zero capacity") || !strings.Contains(logs.String(), bootPrerequisites) {
					t.Error("startup log did not announce polling and link the boot prerequisites")
				}
				if timeoutErr := ctx.Err(); timeoutErr != context.Canceled {
					t.Errorf("launcher didn't finish the reconnect scenario: %v", timeoutErr)
				}
				if !polling.ackedReplay.Load() || polling.publicChecks.Load() != 2 || !polling.closedFirst.Load() || polling.sessions.Load() != 2 {
					t.Errorf("expected to withhold acknowledgement and reconnect until private again; checks=%d, replay acknowledged=%t, closed=%t, sessions=%d",
						polling.publicChecks.Load(), polling.ackedReplay.Load(), polling.closedFirst.Load(), polling.sessions.Load())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("startup returned %v, want an error containing %q", err, tt.want)
			}
		})
	}
	if n := plainRequests.Load(); n != 0 {
		t.Errorf("followed %d HTTPS-to-HTTP redirects", n)
	}
}

// The first session polls a private group. After it acknowledges the first
// offer without claiming it, the group turns public. It returns to private
// after the launcher checks visibility on the first reconnect attempt.
type privacyPollingFixture struct {
	stop         context.CancelFunc
	create       bool
	publicEvent  string
	public       atomic.Bool
	publicChecks atomic.Int32
	sessions     atomic.Int32
	closedFirst  atomic.Bool
	privateAgain atomic.Bool
	ackedReplay  atomic.Bool
}

func (f *privacyPollingFixture) serveActions(t *testing.T, w http.ResponseWriter, r *http.Request) {
	const (
		sets     = "/_apis/runtime/runnerscalesets"
		sessions = sets + "/9/sessions"
		firstID  = "00000000-0000-0000-0000-000000000001"
		secondID = "00000000-0000-0000-0000-000000000002"
	)
	checkCapacity := func() {
		if got := r.Header.Get(scaleset.HeaderScaleSetMaxCapacity); got != "0" {
			t.Errorf("poll capacity = %q, want 0", got)
		}
	}
	jobMessage := func(id int, body string) {
		fmt.Fprintf(w, `{"messageId":%d,"messageType":"RunnerScaleSetJobMessages","statistics":{"totalAvailableJobs":1},"body":%q}`, id, body)
	}
	job := fmt.Sprintf(`[{"messageType":%q,"runnerRequestId":43}]`, f.publicEvent)
	if f.publicEvent == "statistics-only" {
		job = `[]`
	}
	switch r.Method + " " + r.URL.Path {
	case "GET " + sets:
		if f.create {
			fmt.Fprint(w, `{"count":0,"value":[]}`)
		} else {
			fmt.Fprint(w, `{"count":1,"value":[{"id":9,"runnerGroupId":37}]}`)
		}
	case "POST " + sets:
		var s scaleset.RunnerScaleSet
		const name = "cgwalters.bcvk-u1.large"
		if !f.create || json.NewDecoder(r.Body).Decode(&s) != nil || s.RunnerGroupID != 37 ||
			s.Name != name || len(s.Labels) != 1 || s.Labels[0].Name != name {
			t.Error("unexpected scale set creation request")
			http.Error(w, "unexpected scale set", http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, `{"id":9,"runnerGroupId":37}`)
	case "GET " + sets + "/9":
		fmt.Fprint(w, `{"id":9,"runnerGroupId":37}`)
	case "POST " + sessions:
		n := f.sessions.Add(1)
		id := firstID
		if n == 2 {
			id = secondID
			if !f.closedFirst.Load() || f.publicChecks.Load() != 2 || !f.privateAgain.Load() {
				t.Error("reconnected before closing the first session and verifying the group was private again")
			}
		} else if n > 2 {
			// Shutdown can race the next reconnect after closing session two.
			<-r.Context().Done()
			return
		}
		fmt.Fprintf(w, `{"sessionId":%q,"messageQueueUrl":%q,"messageQueueAccessToken":"queue","statistics":{}}`, id, fmt.Sprintf("https://%s/messages/%d", r.Host, n))
	case "GET /messages/1":
		checkCapacity()
		switch r.URL.Query().Get("lastMessageId") {
		case "":
			jobMessage(1, `[{"messageType":"JobAvailable","runnerRequestId":42}]`)
		case "1":
			f.public.Store(true)
			jobMessage(2, job)
		default:
			t.Errorf("unexpected poll after message %q", r.URL.Query().Get("lastMessageId"))
			http.NotFound(w, r)
		}
	case "DELETE /messages/1/1":
		w.WriteHeader(http.StatusNoContent)
	case "DELETE " + sessions + "/" + firstID:
		f.closedFirst.Store(true)
		w.WriteHeader(http.StatusNoContent)
	case "GET /messages/2":
		checkCapacity()
		jobMessage(2, job)
	case "DELETE /messages/2/2":
		f.ackedReplay.Store(true)
		w.WriteHeader(http.StatusNoContent)
		f.stop()
	case "DELETE " + sessions + "/" + secondID:
		w.WriteHeader(http.StatusNoContent)
	default:
		// This includes acquisitions, JIT registrations and acknowledgments
		// of the public group's message, none of which should be sent.
		t.Errorf("unexpected Actions request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

func TestReadPrivateKey(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	// The PEM type is assembled so no key header appears in the source.
	keyType := strings.Join([]string{"RSA", "PRIVATE", "KEY"}, " ")
	dir := t.TempDir()
	tests := []struct {
		name string
		data []byte
		mode os.FileMode
		err  string
	}{
		{name: "pkcs1", data: pem.EncodeToMemory(&pem.Block{Type: keyType, Bytes: x509.MarshalPKCS1PrivateKey(key)})},
		{name: "pkcs8", data: pem.EncodeToMemory(&pem.Block{Type: keyType, Bytes: pkcs8})},
		{name: "group readable", data: pem.EncodeToMemory(&pem.Block{Type: keyType, Bytes: pkcs8}), mode: 0o640, err: "no group or other permissions"},
		{name: "world readable", data: pem.EncodeToMemory(&pem.Block{Type: keyType, Bytes: pkcs8}), mode: 0o604, err: "no group or other permissions"},
		{name: "not PEM", data: []byte("not-a-key-0123"), err: "no PEM block"},
		{name: "not a key", data: pem.EncodeToMemory(&pem.Block{Type: keyType, Bytes: []byte("not-a-key-0123")}), err: "neither PKCS #1 nor PKCS #8"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(dir, tt.name)
			if err := os.WriteFile(path, tt.data, 0o600); err != nil {
				t.Fatal(err)
			}
			if tt.mode != 0 {
				if err := os.Chmod(path, tt.mode); err != nil {
					t.Fatal(err)
				}
			}
			signer, err := readPrivateKey(path)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) || strings.Contains(err.Error(), "not-a-key") {
					t.Fatalf("got %v, want an error containing %q and nothing of the file", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			jwt, err := (&scaleset.SignerJWTProvider{ClientID: "Iv1.0123", Signer: signer}).Token(t.Context())
			if err != nil || strings.Count(jwt, ".") != 2 {
				t.Errorf("signing a JWT: %q, %v", jwt, err)
			}
		})
	}
}
