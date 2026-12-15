package polyrepo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
)

// ReadLocalRepositoryMap reads the generated local skill without modifying it.
func ReadLocalRepositoryMap(path string) ([]Repository, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("local repository map is unavailable: %w", err)
	}
	defer file.Close()
	const limit = 16 << 20
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read local repository map: %w", err)
	}
	if len(data) > limit {
		return nil, errors.New("local repository map is too large")
	}
	repositories, err := ParseRepositoryMap(string(data))
	if err != nil {
		return nil, fmt.Errorf("invalid local repository map: %w", err)
	}
	return repositories, nil
}

type Gateway struct {
	targetsPath  string
	handoffPath  string
	cache        *RepositoryCache
	http         *http.Client
	localMapPath string
}

func NewGateway(targetsPath, handoffPath string, cache *RepositoryCache, transport *http.Client) *Gateway {
	return NewGatewayWithLocalMap(targetsPath, handoffPath, cache, transport, "/run/aact-dependencies/git-repo-map/SKILL.md")
}

func NewGatewayWithLocalMap(targetsPath, handoffPath string, cache *RepositoryCache, transport *http.Client, localMapPath string) *Gateway {
	return &Gateway{targetsPath: targetsPath, handoffPath: handoffPath, cache: cache, http: transport, localMapPath: localMapPath}
}

func (g *Gateway) ListTargets() ([]string, error) {
	targets, err := LoadTargets(g.targetsPath)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(targets)+1)
	names = append(names, "local")
	for _, target := range targets {
		names = append(names, target.Name)
	}
	return names, nil
}

func (g *Gateway) ListRepositories(targetName string) ([]Repository, error) {
	if targetName == "local" {
		return ReadLocalRepositoryMap(g.localMapPath)
	}
	target, err := g.configuredTarget(targetName)
	if err != nil {
		return nil, err
	}
	if g.cache == nil {
		return nil, errors.New("repository map is unavailable")
	}
	repositories, ok, err := g.cache.GetForAddress(targetName, target.Address)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("target repository map has not been refreshed")
	}
	return repositories, nil
}

func (g *Gateway) configuredTarget(name string) (Target, error) {
	targets, err := LoadTargets(g.targetsPath)
	if err != nil {
		return Target{}, err
	}
	for _, target := range targets {
		if target.Name == name {
			return target, nil
		}
	}
	return Target{}, errors.New("target is not configured")
}

func (g *Gateway) clientForConfiguredTarget(ctx context.Context, target Target) (*OpenCodeClient, error) {
	password := ""
	if target.PasswordPath != "" {
		var err error
		password, err = ReadVaultPassword(ctx, g.handoffPath, target.PasswordPath)
		if err != nil {
			return nil, err
		}
	}
	return NewOpenCodeClient(target.Address, password, g.http)
}

func (g *Gateway) clientForRepository(ctx context.Context, targetName, directory string) (*OpenCodeClient, error) {
	if targetName == "local" {
		repos, err := ReadLocalRepositoryMap(g.localMapPath)
		if err != nil {
			return nil, err
		}
		for _, repo := range repos {
			if repo.Path == directory {
				return g.localClient(ctx)
			}
		}
		return nil, errors.New("project is not in the local repository map")
	}
	if g.cache == nil {
		return nil, errors.New("repository map is unavailable")
	}
	target, err := g.configuredTarget(targetName)
	if err != nil {
		return nil, err
	}
	repos, ok, err := g.cache.GetForAddress(targetName, target.Address)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("target repository map has not been refreshed")
	}
	found := false
	for _, repository := range repos {
		if repository.Path == directory {
			found = true
			break
		}
	}
	if !found {
		return nil, errors.New("project is not in the target's repository map")
	}
	return g.clientForConfiguredTarget(ctx, target)
}

func (g *Gateway) localClient(ctx context.Context) (*OpenCodeClient, error) {
	address := os.Getenv("AACT_POLYREPO_LOCAL_ADDRESS")
	if address == "" {
		return nil, errors.New("local OpenCode server address is not configured")
	}
	password := ""
	marker := os.Getenv("AACT_VAULT_SECRET_INPUT_AACT_POLYREPO_LOCAL_PASSWORD")
	if marker != "" {
		if marker != "local_password" {
			return nil, errors.New("invalid local OpenCode credential configuration")
		}
		var err error
		password, err = ReadVaultInput(ctx, g.handoffPath, marker)
		if err != nil {
			return nil, fmt.Errorf("local OpenCode credential unavailable: %w", err)
		}
	}
	client, err := NewOpenCodeClient(address, password, g.http)
	if err != nil {
		return nil, fmt.Errorf("invalid local OpenCode server address: %w", err)
	}
	return client, nil
}

// RefreshRepositoryMap replaces only the selected machine's cached local map.
func (g *Gateway) RefreshRepositoryMap(ctx context.Context, target string) ([]Repository, error) {
	if target == "local" {
		return nil, errors.New("scan and save the local repository map in AACT")
	}
	if g.cache == nil {
		return nil, errors.New("repository map is unavailable")
	}
	configured, err := g.configuredTarget(target)
	if err != nil {
		return nil, err
	}
	client, err := g.clientForConfiguredTarget(ctx, configured)
	if err != nil {
		return nil, err
	}
	repositories, err := client.RepositoryMap(ctx)
	if err != nil {
		return nil, err
	}
	if err := g.cache.ReplaceForAddress(target, configured.Address, repositories); err != nil {
		return nil, err
	}
	return repositories, nil
}

// CombinedRepositoryMap returns the cached maps of configured machines.
func (g *Gateway) CombinedRepositoryMap() (map[string][]Repository, error) {
	if g.cache == nil {
		return nil, errors.New("repository map is unavailable")
	}
	targets, err := LoadTargets(g.targetsPath)
	if err != nil {
		return nil, err
	}
	local, err := ReadLocalRepositoryMap(g.localMapPath)
	if err != nil {
		return nil, err
	}
	combined := make(map[string][]Repository, len(targets)+1)
	combined["local"] = local
	for _, target := range targets {
		repos, ok, err := g.cache.GetForAddress(target.Name, target.Address)
		if err != nil {
			return nil, err
		}
		if ok {
			combined[target.Name] = repos
		}
	}
	return combined, nil
}

func (g *Gateway) ListSessions(ctx context.Context, target, directory string) ([]Session, error) {
	client, err := g.clientForRepository(ctx, target, directory)
	if err != nil {
		return nil, err
	}
	return client.ListSessions(ctx, directory)
}

func (g *Gateway) CreateSession(ctx context.Context, target, directory, title string) (Session, error) {
	client, err := g.clientForRepository(ctx, target, directory)
	if err != nil {
		return Session{}, err
	}
	return client.CreateSession(ctx, directory, title)
}

func (g *Gateway) ListMessages(ctx context.Context, target, directory, session string) ([]json.RawMessage, error) {
	client, err := g.clientForRepository(ctx, target, directory)
	if err != nil {
		return nil, err
	}
	return client.ListMessages(ctx, directory, session)
}

func (g *Gateway) PendingPermissions(ctx context.Context, target, directory, session string) ([]Permission, error) {
	client, err := g.clientForRepository(ctx, target, directory)
	if err != nil {
		return nil, err
	}
	return client.PendingPermissions(ctx, directory, session)
}

func (g *Gateway) StartPrompt(ctx context.Context, target, directory, session, text string) (*EventStream, string, error) {
	client, err := g.clientForRepository(ctx, target, directory)
	if err != nil {
		return nil, "", err
	}
	return client.StartPrompt(ctx, directory, session, text)
}

// SendMessage submits a prompt to a root session and waits for its own turn to
// finish. A completion event for a previously busy turn or a child session is
// not the completion of the submitted prompt.
func (g *Gateway) SendMessage(ctx context.Context, target, directory, session, text string, permission func(Permission) error) (json.RawMessage, error) {
	client, err := g.clientForRepository(ctx, target, directory)
	if err != nil {
		return nil, err
	}
	stream, promptID, err := client.StartPrompt(ctx, directory, session, text)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	seenPermissions := map[string]bool{}
	reportPermission := func(p Permission) error {
		if permission == nil || (p.ID != "" && seenPermissions[p.ID]) {
			return nil
		}
		if p.ID != "" {
			seenPermissions[p.ID] = true
		}
		return permission(p)
	}
	pending, err := client.locationPermissions(ctx, directory)
	if err != nil {
		return nil, fmt.Errorf("could not check pending OpenCode permissions: %w", err)
	}
	for _, p := range pending {
		if !ownsSession(ctx, client, session, p.SessionID) {
			continue
		}
		if err := reportPermission(p); err != nil {
			return nil, fmt.Errorf("permission notice failed; the target session may still be waiting: %w", err)
		}
	}
	delivered := false
	for {
		raw, err := stream.Next()
		if err != nil {
			return nil, fmt.Errorf("OpenCode event stream ended before the prompt completed: %w", err)
		}
		var event struct {
			Type string `json:"type"`
			Data struct {
				SessionID string          `json:"sessionID"`
				InboxID   string          `json:"inboxID"`
				ID        string          `json:"id"`
				Action    string          `json:"action"`
				Resources []string        `json:"resources"`
				Message   string          `json:"message"`
				Error     json.RawMessage `json:"error"`
				Reason    string          `json:"reason"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &event); err != nil {
			return nil, errors.New("invalid OpenCode event")
		}
		if event.Type == "permission.asked" && permission != nil && ownsSession(ctx, client, session, event.Data.SessionID) {
			if err := reportPermission(Permission{ID: event.Data.ID, SessionID: event.Data.SessionID, Action: event.Data.Action, Resources: event.Data.Resources, Message: event.Data.Message}); err != nil {
				return nil, fmt.Errorf("permission notice failed; the target session may still be waiting: %w", err)
			}
		}
		if event.Data.SessionID != session {
			continue
		}
		if event.Type == "session.inbox.delivered" && event.Data.InboxID == promptID {
			delivered = true
			continue
		}
		if event.Type == "session.inbox.cancelled" && event.Data.InboxID == promptID {
			return nil, errors.New("OpenCode cancelled the submitted prompt")
		}
		if !delivered {
			continue
		}
		switch event.Type {
		case "session.execution.failed":
			return nil, fmt.Errorf("OpenCode execution failed: %s", event.Data.Error)
		case "session.execution.interrupted":
			return nil, fmt.Errorf("OpenCode execution interrupted: %s", event.Data.Reason)
		case "session.execution.succeeded":
			messages, err := client.ListMessages(ctx, directory, session)
			if err != nil {
				return nil, err
			}
			return finalPromptMessage(messages, promptID)
		}
	}
}

var errOriginSessionNotFound = errors.New("calling session was not found on the configured local OpenCode server")

func (g *Gateway) originatingSession(ctx context.Context, session string) (*OpenCodeClient, error) {
	if session == "" || session == "." || session == ".." || url.PathEscape(session) != session {
		return nil, errors.New("calling OpenCode session ID is missing or invalid")
	}
	client, err := g.localClient(ctx)
	if err != nil {
		return nil, err
	}
	var response struct {
		Data Session `json:"data"`
	}
	if err := client.request(ctx, http.MethodGet, "/api/session/"+session, nil, nil, &response); err != nil {
		var status *openCodeHTTPError
		if errors.As(err, &status) && status.status == http.StatusNotFound {
			return nil, errOriginSessionNotFound
		}
		return nil, fmt.Errorf("cannot locate calling session on configured local OpenCode server (ACP clients may use a private server): %w", err)
	}
	if response.Data.ID != session {
		return nil, errors.New("configured local OpenCode server did not return the calling session")
	}
	return client, nil
}

func notifyOrigin(ctx context.Context, client *OpenCodeClient, session, message string) error {
	var response struct {
		Data struct {
			ID        string `json:"id"`
			SessionID string `json:"sessionID"`
		} `json:"data"`
	}
	body := map[string]any{"text": message, "description": message, "resume": false}
	if err := client.request(ctx, http.MethodPost, "/api/session/"+session+"/synthetic", nil, body, &response); err != nil {
		return err
	}
	if response.Data.ID == "" || response.Data.SessionID != session {
		return errors.New("local OpenCode server did not confirm the permission notice")
	}
	return nil
}

func ownsSession(ctx context.Context, client *OpenCodeClient, root, candidate string) bool {
	seen := map[string]bool{}
	for candidate != "" && !seen[candidate] {
		if candidate == root {
			return true
		}
		if candidate == "." || candidate == ".." || url.PathEscape(candidate) != candidate {
			return false
		}
		seen[candidate] = true
		var response struct {
			Data Session `json:"data"`
		}
		if err := client.request(ctx, http.MethodGet, "/api/session/"+candidate, nil, nil, &response); err != nil || response.Data.ID != candidate {
			return false
		}
		candidate = response.Data.ParentID
	}
	return false
}

func finalPromptMessage(messages []json.RawMessage, promptID string) (json.RawMessage, error) {
	found := false
	var answer json.RawMessage
	for _, raw := range messages {
		var message struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Outcome string `json:"outcome"`
		}
		if json.Unmarshal(raw, &message) != nil {
			return nil, errors.New("invalid OpenCode session message")
		}
		if !found {
			found = message.ID == promptID
			continue
		}
		if message.Type == "assistant" {
			answer = raw
		}
		if message.Type == "idle" {
			if message.Outcome != "succeeded" {
				return nil, fmt.Errorf("OpenCode prompt ended with outcome %q", message.Outcome)
			}
			if answer == nil {
				return nil, errors.New("OpenCode completed the prompt without an assistant response")
			}
			return answer, nil
		}
	}
	return nil, errors.New("OpenCode has not recorded the completed prompt and response")
}
