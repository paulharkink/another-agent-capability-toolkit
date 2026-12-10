package polyrepo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/versioninfo"
)

type targetArgs struct {
	Target string `json:"target" jsonschema:"Configured target name"`
}
type projectArgs struct {
	Target    string `json:"target" jsonschema:"Configured target name"`
	Directory string `json:"directory" jsonschema:"Repository directory from that target's repository map"`
}
type createArgs struct {
	Target    string `json:"target" jsonschema:"Configured target name"`
	Directory string `json:"directory" jsonschema:"Repository directory from that target's repository map"`
	Title     string `json:"title" jsonschema:"Title for the new conversation"`
}
type sessionArgs struct {
	Target    string `json:"target" jsonschema:"Configured target name"`
	Directory string `json:"directory" jsonschema:"Repository directory from that target's repository map"`
	Session   string `json:"session" jsonschema:"Root conversation ID in the selected repository"`
}
type messageArgs struct {
	Target    string `json:"target" jsonschema:"Configured target name"`
	Directory string `json:"directory" jsonschema:"Repository directory from that target's repository map"`
	Session   string `json:"session" jsonschema:"Root conversation ID in the selected repository"`
	Text      string `json:"text" jsonschema:"Message to send to the selected conversation"`
}

func mcpResult(value any, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return nil, nil, err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}, nil, nil
}

// MCPHandler exposes project and real-session operations over MCP.
func MCPHandler(gateway *Gateway) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "polyrepo", Version: versioninfo.Version}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "list_targets", Description: "List configured machines."}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return mcpResult(gateway.ListTargets())
	})
	mcp.AddTool(server, &mcp.Tool{Name: "refresh_repository_map", Description: "Explicitly refresh a configured machine's local repository map through its OpenCode service."}, func(ctx context.Context, _ *mcp.CallToolRequest, args targetArgs) (*mcp.CallToolResult, any, error) {
		return mcpResult(gateway.RefreshRepositoryMap(ctx, args.Target))
	})
	mcp.AddTool(server, &mcp.Tool{Name: "polyrepo_map", Description: "Get this machine's repository map and cached maps from configured machines, including their notes."}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return mcpResult(gateway.CombinedRepositoryMap())
	})
	mcp.AddTool(server, &mcp.Tool{Name: "list_repositories", Description: "List repositories in a configured machine's cached map."}, func(_ context.Context, _ *mcp.CallToolRequest, args targetArgs) (*mcp.CallToolResult, any, error) {
		return mcpResult(gateway.ListRepositories(args.Target))
	})
	mcp.AddTool(server, &mcp.Tool{Name: "list_sessions", Description: "List root conversations in a selected repository."}, func(ctx context.Context, _ *mcp.CallToolRequest, args projectArgs) (*mcp.CallToolResult, any, error) {
		return mcpResult(gateway.ListSessions(ctx, args.Target, args.Directory))
	})
	mcp.AddTool(server, &mcp.Tool{Name: "create_session", Description: "Create a root conversation in a selected repository."}, func(ctx context.Context, _ *mcp.CallToolRequest, args createArgs) (*mcp.CallToolResult, any, error) {
		return mcpResult(gateway.CreateSession(ctx, args.Target, args.Directory, args.Title))
	})
	mcp.AddTool(server, &mcp.Tool{Name: "read_session_messages", Description: "Read messages from a selected repository's root conversation."}, func(ctx context.Context, _ *mcp.CallToolRequest, args sessionArgs) (*mcp.CallToolResult, any, error) {
		return mcpResult(gateway.ListMessages(ctx, args.Target, args.Directory, args.Session))
	})
	mcp.AddTool(server, &mcp.Tool{Name: "pending_permissions", Description: "Read pending permission requests without answering them."}, func(ctx context.Context, _ *mcp.CallToolRequest, args sessionArgs) (*mcp.CallToolResult, any, error) {
		return mcpResult(gateway.PendingPermissions(ctx, args.Target, args.Directory, args.Session))
	})
	mcp.AddTool(server, &mcp.Tool{Name: "send_message", Description: "Send a message to an existing root conversation and wait for its response. If permission is needed, handle it in that conversation."}, func(ctx context.Context, req *mcp.CallToolRequest, args messageArgs) (*mcp.CallToolResult, any, error) {
		caller, _ := req.Params.Meta["ai.opencode/sessionID"].(string)
		if args.Target == "local" && caller != "" && args.Session == caller {
			return nil, nil, errors.New("cannot send a message to the calling session while it is waiting for this tool")
		}
		origin, err := gateway.originatingSession(ctx, caller)
		originUnavailable := errors.Is(err, errOriginSessionNotFound)
		if err != nil && !originUnavailable {
			return nil, nil, err
		}
		progress := 0.0
		var noticeErr error
		if originUnavailable {
			noticeErr = errors.New("calling session was not found on the configured local OpenCode server; permission notices cannot be sent there (ACP may use a private server)")
			if token := req.Params.GetProgressToken(); token != nil {
				progress++
				_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: token, Progress: progress, Message: noticeErr.Error()})
			}
		}
		result, workErr := gateway.SendMessage(ctx, args.Target, args.Directory, args.Session, args.Text, func(permission Permission) error {
			message := fmt.Sprintf("Permission requested for %s in session %s on %s. Open the conversation in %s and handle it there. This notice is visible in the OpenCode TUI; ACP clients may not display it.", permission.Action, permission.SessionID, args.Target, args.Directory)
			if token := req.Params.GetProgressToken(); token != nil {
				progress++
				_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: token, Progress: progress, Message: message})
			}
			if origin == nil {
				return nil
			}
			if err := notifyOrigin(ctx, origin, caller, message); err != nil {
				noticeErr = errors.Join(noticeErr, fmt.Errorf("a permission notice could not be delivered to the originating session: %w", err))
				if token := req.Params.GetProgressToken(); token != nil {
					progress++
					_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: token, Progress: progress, Message: "Could not deliver the permission notice to the originating session. The target conversation is still waiting for permission."})
				}
			}
			return nil
		})
		if workErr != nil {
			if noticeErr != nil {
				return nil, nil, errors.Join(workErr, fmt.Errorf("permission-notice warning: %w", noticeErr))
			}
			return nil, nil, workErr
		}
		response, output, err := mcpResult(result, nil)
		if err == nil && noticeErr != nil {
			response.Content = append(response.Content, &mcp.TextContent{Text: fmt.Sprintf("Warning: %v", noticeErr)})
		}
		return response, output, err
	})
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
}
