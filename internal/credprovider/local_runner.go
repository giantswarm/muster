package credprovider

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/logging"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// LocalRunnerPath is the HTTP path a person's local runner fetches the
// person's token from for a Session it runs on their machine.
const LocalRunnerPath = "/local-runner/credentials"

// maxLocalRunnerRequestBytes bounds a credential request body.
const maxLocalRunnerRequestBytes = 4 << 10

// localSessionPattern is a local runner's name for its Session: printable,
// no spaces, at most 253 characters.
var localSessionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,252}$`)

// LocalRunnerRequest is the body of POST /local-runner/credentials.
type LocalRunnerRequest struct {
	// Session names the Session the runner runs, for the audit log.
	Session string `json:"session"`
	// Provider is the provider instance whose grant the Session's git or API
	// requests carry.
	Provider string `json:"provider"`
	// Use is git (the token with the provider's git user name) or api (the
	// token alone).
	Use string `json:"use"`
}

// LocalRunnerCredential answers a credential request. Username is set for
// git: the runner sends Basic username:token, as the egress gateway does.
type LocalRunnerCredential struct {
	Provider  string    `json:"provider"`
	Use       string    `json:"use"`
	Username  string    `json:"username,omitempty"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt,omitzero"`
}

// LocalRunners reports whether the provider answers local runners.
func (p *Provider) LocalRunners() bool { return len(p.localClients) > 0 && p.localIssuer != "" }

// localRunnerClient returns the local runner client a request's bearer was
// issued to: an ID token of muster's identity provider whose azp is a
// configured client and which names no acting party. The OAuth middleware
// verified the bearer before this runs, so its claims are read unverified;
// a muster access token, which is no such ID token, never passes.
func (p *Provider) localRunnerClient(r *http.Request) (string, bool) {
	scheme, bearer, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	bearer = strings.TrimSpace(bearer)
	if !ok || !strings.EqualFold(scheme, "Bearer") || bearer == "" {
		return "", false
	}
	iss, err := pkgoauth.Issuer(bearer)
	if err != nil || strings.TrimSuffix(iss, "/") != p.localIssuer {
		return "", false
	}
	if act, err := pkgoauth.HasActor(bearer); err != nil || act {
		return "", false
	}
	azp, err := pkgoauth.AuthorizedParty(bearer)
	if err != nil || !slices.Contains(p.localClients, azp) {
		return "", false
	}
	return azp, true
}

// HandleLocalRunnerCredential is POST /local-runner/credentials: a person's
// local runner, signed in as the person through a local runner client, gets
// the person's current access token of a releasable provider for a Session it
// runs, and adds it to that Session's git or API requests itself, as the
// egress gateway does in the cluster. Only the access token leaves muster,
// never the refresh token. Every answer and refusal is logged.
func (p *Provider) HandleLocalRunnerCredential(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sub := api.GetSubjectFromContext(r.Context())
	if sub == "" {
		http.Error(w, "unauthorized: no person identity", http.StatusUnauthorized)
		return
	}
	client, ok := p.localRunnerClient(r)
	refuse := func(code int, reason string, attrs ...slog.Attr) {
		logging.WarnWithAttrs(logSubsystem, "credential_refused", append([]slog.Attr{
			slog.String("reason", reason), slog.String("sub", sub), slog.String("runner", client),
		}, attrs...)...)
		http.Error(w, http.StatusText(code)+": "+reason, code)
	}
	if !ok {
		refuse(http.StatusForbidden, "the bearer is not a local runner's sign-in")
		return
	}

	var req LocalRunnerRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxLocalRunnerRequestBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !localSessionPattern.MatchString(req.Session) {
		http.Error(w, "bad request: session must be 1 to 253 characters of letters, digits and ._:/@-", http.StatusBadRequest)
		return
	}
	if req.Use != useGit && req.Use != useAPI {
		http.Error(w, "bad request: use must be git or api", http.StatusBadRequest)
		return
	}
	who := []slog.Attr{slog.String("session", req.Session), slog.String("provider", req.Provider), slog.String("use", req.Use)}
	issuer, ok := p.releasable[req.Provider]
	if !ok {
		refuse(http.StatusForbidden, "provider is not releasable", who...)
		return
	}
	token := p.grants(r.Context(), sub, issuer)
	if token == nil || token.AccessToken == "" {
		refuse(http.StatusNotFound, p.noGrantReason(req.Provider), who...)
		return
	}

	answer := LocalRunnerCredential{Provider: req.Provider, Use: req.Use, Token: token.AccessToken, ExpiresAt: token.ExpiresAt}
	if req.Use == useGit {
		answer.Username = p.gitUsers[req.Provider]
		if answer.Username == "" {
			answer.Username = DefaultGitUser
		}
	}
	logging.InfoWithAttrs(logSubsystem, "credential_released", append(who,
		slog.String("sub", sub), slog.String("runner", client), slog.Time("expiresAt", token.ExpiresAt))...)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}
