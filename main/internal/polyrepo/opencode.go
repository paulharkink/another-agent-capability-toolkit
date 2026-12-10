// Package polyrepo implements communication with OpenCode services.
package polyrepo

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

type EventStream struct {
	body    io.ReadCloser
	scanner *bufio.Scanner
}

func (s *EventStream) Close() error { return s.body.Close() }

func (s *EventStream) Next() (json.RawMessage, error) {
	var data []string
	for s.scanner.Scan() {
		line := s.scanner.Text()
		if line == "" {
			if len(data) == 0 {
				continue
			}
			raw := json.RawMessage(strings.Join(data, "\n"))
			if !json.Valid(raw) {
				return nil, errors.New("invalid OpenCode event")
			}
			return raw, nil
		}
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := s.scanner.Err(); err != nil {
		return nil, err
	}
	return nil, io.EOF
}

type OpenCodeClient struct {
	base     *url.URL
	password string
	http     *http.Client
}

type openCodeHTTPError struct{ status int }

func (e *openCodeHTTPError) Error() string {
	return fmt.Sprintf("OpenCode request failed with HTTP %d", e.status)
}

type Session struct {
	ID       string `json:"id"`
	Title    string `json:"title,omitempty"`
	ParentID string `json:"parentID,omitempty"`
	Location struct {
		Directory string `json:"directory"`
	} `json:"location"`
}

type Permission struct {
	ID        string   `json:"id"`
	SessionID string   `json:"sessionID"`
	Action    string   `json:"action"`
	Resources []string `json:"resources"`
	Message   string   `json:"message,omitempty"`
}

func NewOpenCodeClient(address, password string, transport *http.Client) (*OpenCodeClient, error) {
	base, err := url.Parse(address)
	if err != nil || base == nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, errors.New("OpenCode address must be an HTTP(S) URL without credentials, query, or fragment")
	}
	if transport == nil {
		transport = http.DefaultClient
	}
	return &OpenCodeClient{base: base, password: password, http: transport}, nil
}

func (c *OpenCodeClient) request(ctx context.Context, method, path string, query url.Values, body any, result any) error {
	endpoint := *c.base
	endpoint.Path = strings.TrimRight(c.base.Path, "/") + path
	endpoint.RawQuery = query.Encode()
	var input io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		input = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), input)
	if err != nil {
		return errors.New("invalid OpenCode request")
	}
	req.SetBasicAuth("opencode", c.password)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("OpenCode request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &openCodeHTTPError{status: resp.StatusCode}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(result); err != nil {
		return fmt.Errorf("invalid OpenCode response: %w", err)
	}
	return nil
}

// RepositoryMap reads the locally installed map from the server's skill inventory.
func (c *OpenCodeClient) RepositoryMap(ctx context.Context) ([]Repository, error) {
	var response struct {
		Data []struct {
			ID      string `json:"id"`
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := c.request(ctx, http.MethodGet, "/api/skill", nil, nil, &response); err != nil {
		return nil, err
	}
	var content string
	seen := false
	for _, skill := range response.Data {
		if skill.ID != "git-repo-map" {
			continue
		}
		if seen {
			return nil, errors.New("OpenCode returned duplicate repository map skills")
		}
		seen, content = true, skill.Content
	}
	if !seen || strings.TrimSpace(content) == "" {
		return nil, errors.New("OpenCode repository map skill is unavailable or empty")
	}
	return ParseRepositoryMap(content)
}

func (c *OpenCodeClient) ListSessions(ctx context.Context, directory string) ([]Session, error) {
	if strings.TrimSpace(directory) == "" {
		return nil, errors.New("project directory is required")
	}
	query := url.Values{"directory": {directory}, "parentID": {"null"}}
	seen := map[string]bool{}
	var sessions []Session
	for {
		var page struct {
			Data   []Session `json:"data"`
			Cursor struct {
				Next string `json:"next"`
			} `json:"cursor"`
		}
		if err := c.request(ctx, http.MethodGet, "/api/session", query, nil, &page); err != nil {
			return nil, err
		}
		for _, session := range page.Data {
			if session.ID == "" || session.ParentID != "" || session.Location.Directory != directory {
				return nil, errors.New("OpenCode returned a session outside the selected project or a child session")
			}
			sessions = append(sessions, session)
		}
		if page.Cursor.Next == "" {
			return sessions, nil
		}
		if seen[page.Cursor.Next] {
			return nil, errors.New("OpenCode returned a repeated session cursor")
		}
		seen[page.Cursor.Next] = true
		query = url.Values{"cursor": {page.Cursor.Next}}
	}
}

func (c *OpenCodeClient) CreateSession(ctx context.Context, directory, title string) (Session, error) {
	var response struct {
		Data Session `json:"data"`
	}
	if strings.TrimSpace(directory) == "" {
		return response.Data, errors.New("project directory is required")
	}
	body := map[string]any{"location": map[string]string{"directory": directory}, "title": title}
	if err := c.request(ctx, http.MethodPost, "/api/session", nil, body, &response); err != nil {
		return Session{}, err
	}
	if response.Data.ID == "" || response.Data.ParentID != "" || response.Data.Location.Directory != directory {
		return Session{}, errors.New("OpenCode did not create a root session in the selected project")
	}
	return response.Data, nil
}

func (c *OpenCodeClient) GetSession(ctx context.Context, directory, id string) (Session, error) {
	if strings.TrimSpace(directory) == "" || id == "" || id == "." || id == ".." || url.PathEscape(id) != id {
		return Session{}, errors.New("project directory and valid session ID are required")
	}
	var response struct {
		Data Session `json:"data"`
	}
	if err := c.request(ctx, http.MethodGet, "/api/session/"+id, nil, nil, &response); err != nil {
		return Session{}, err
	}
	if response.Data.ID != id || response.Data.ParentID != "" || response.Data.Location.Directory != directory {
		return Session{}, errors.New("session is not a root session in the selected project")
	}
	return response.Data, nil
}

func (c *OpenCodeClient) ListMessages(ctx context.Context, directory, id string) ([]json.RawMessage, error) {
	if _, err := c.GetSession(ctx, directory, id); err != nil {
		return nil, err
	}
	query := url.Values{"order": {"asc"}}
	seen := map[string]bool{}
	var messages []json.RawMessage
	for {
		var page struct {
			Data   []json.RawMessage `json:"data"`
			Cursor struct {
				Next string `json:"next"`
			} `json:"cursor"`
		}
		if err := c.request(ctx, http.MethodGet, "/api/session/"+id+"/message", query, nil, &page); err != nil {
			return nil, err
		}
		messages = append(messages, page.Data...)
		if page.Cursor.Next == "" {
			return messages, nil
		}
		if seen[page.Cursor.Next] {
			return nil, errors.New("OpenCode returned a repeated message cursor")
		}
		seen[page.Cursor.Next] = true
		query = url.Values{"cursor": {page.Cursor.Next}}
	}
}

func (c *OpenCodeClient) PendingPermissions(ctx context.Context, directory, id string) ([]Permission, error) {
	if _, err := c.GetSession(ctx, directory, id); err != nil {
		return nil, err
	}
	var response struct {
		Data []Permission `json:"data"`
	}
	if err := c.request(ctx, http.MethodGet, "/api/session/"+id+"/permission", nil, nil, &response); err != nil {
		return nil, err
	}
	for _, permission := range response.Data {
		if permission.SessionID != id {
			return nil, errors.New("OpenCode returned a permission for a different session")
		}
	}
	return response.Data, nil
}

func (c *OpenCodeClient) locationPermissions(ctx context.Context, directory string) ([]Permission, error) {
	var response struct {
		Data []Permission `json:"data"`
	}
	query := url.Values{"location[directory]": {directory}}
	if err := c.request(ctx, http.MethodGet, "/api/permission/request", query, nil, &response); err != nil {
		return nil, err
	}
	return response.Data, nil
}

func (c *OpenCodeClient) ConnectEvents(ctx context.Context) (*EventStream, error) {
	endpoint := *c.base
	endpoint.Path = strings.TrimRight(c.base.Path, "/") + "/api/event"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, errors.New("invalid OpenCode event request")
	}
	req.SetBasicAuth("opencode", c.password)
	req.Header.Set("Accept", "text/event-stream")
	response, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("OpenCode event connection failed: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, fmt.Errorf("OpenCode event connection failed with HTTP %d", response.StatusCode)
	}
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 4096), 16<<20)
	stream := &EventStream{body: response.Body, scanner: scanner}
	first, err := stream.Next()
	if err != nil {
		stream.Close()
		return nil, fmt.Errorf("OpenCode event connection was not established: %w", err)
	}
	var connected struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(first, &connected) != nil || connected.Type != "server.connected" {
		stream.Close()
		return nil, errors.New("OpenCode event stream did not confirm connection")
	}
	return stream, nil
}

// StartPrompt opens and confirms the event stream before admitting a prompt.
// The returned message ID is an admission receipt, not a completion signal.
func (c *OpenCodeClient) StartPrompt(ctx context.Context, directory, id, text string) (*EventStream, string, error) {
	if _, err := c.GetSession(ctx, directory, id); err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(text) == "" {
		return nil, "", errors.New("prompt text is required")
	}
	stream, err := c.ConnectEvents(ctx)
	if err != nil {
		return nil, "", err
	}
	var receipt struct {
		Data struct {
			ID        string `json:"id"`
			SessionID string `json:"sessionID"`
		} `json:"data"`
	}
	if err := c.request(ctx, http.MethodPost, "/api/session/"+id+"/prompt", nil, map[string]string{"text": text}, &receipt); err != nil {
		stream.Close()
		return nil, "", err
	}
	if receipt.Data.ID == "" || receipt.Data.SessionID != id {
		stream.Close()
		return nil, "", errors.New("invalid OpenCode prompt receipt")
	}
	return stream, receipt.Data.ID, nil
}
