package localmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/ehrlich-b/wingthing/internal/control"
	"github.com/ehrlich-b/wingthing/internal/controlsocket"
)

// ServeLocalWingClient owns only the MCP transport. All authority and execution
// belong to the independently running wing selected by its state directory.
func ServeLocalWingClient(ctx context.Context, version, dir, clientName, conversation string, unsandboxed bool, profile string, in io.Reader, out io.Writer) error {
	client, err := controlsocket.Dial(ctx, dir, controlsocket.Hello{Client: clientName, Conversation: conversation, Unsandboxed: unsandboxed})
	if err != nil {
		return LocalStdioConnectError(conversation, err)
	}
	defer client.Close()
	return ServeLocalWingStdio(ctx, version, client, profile, in, out)
}

// LocalStdioConnectError preserves the recovery guidance for scoped clients.
func LocalStdioConnectError(conversation string, err error) error {
	if conversation != "" && (errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES)) {
		return fmt.Errorf("bound stdio cannot reach the wing control socket under this sandbox policy; use the host mailbox with protected state outside the writable workspace: %w", err)
	}
	return err
}

// ServeLocalWingStdio serves a connected local client. The caller owns client.
func ServeLocalWingStdio(ctx context.Context, version string, client *controlsocket.Client, profile string, in io.Reader, out io.Writer) error {
	proxy := &localWingProxy{version: version, client: client, core: profile == "core"}
	return serveLocalStdio(ctx, in, out, proxy.handle)
}

type localWingProxy struct {
	protocol       mcpProtocolState
	aggregate      bool
	core           bool
	version        string
	client         *controlsocket.Client
	onForwardError func(error)
	forwardTool    func(context.Context, string, json.RawMessage) (map[string]any, bool, error)
}

func coreMCPTool(name string) bool {
	switch name {
	case "wingthing_capabilities", "wing_list", "agent_run", "agent_start", "agent_status",
		"agent_wait", "agent_wait_any", "agent_result", "agent_steer", "agent_stop", "agent_runs":
		return true
	default:
		return false
	}
}

func (s *localWingProxy) handle(ctx context.Context, request localMCPRequest) (localMCPResponse, bool) {
	response := localMCPResponse{JSONRPC: "2.0", ID: request.ID}
	if request.JSONRPC != "2.0" || request.Method == "" {
		response.Error = &localMCPError{Code: -32600, Message: "invalid request"}
		return response, len(request.ID) > 0
	}
	switch request.Method {
	case "initialize":
		version := s.protocol.negotiate(request.Params)
		instructions := "Wingthing manages persistent sessions and bounded agent runs in your local wing. Use terminal tools for PTYs and agent_run for supervised semantic work. Accepted work survives this MCP client exiting."
		if s.core {
			instructions = "Wingthing manages durable agent runs on your local wing. Use agent_run for supervised semantic work and agent_runs to find existing runs."
		}
		if s.aggregate {
			instructions = "Wingthing manages durable agents across your local wing and remembered SSH wings. Call wing_list, then pass wing_id to wing-owned tools. Offline entries stay visible; accepted runs survive SSH and MCP disconnects. Reconcile unknown admissions with the original idempotency_key."
		}
		if s.client.Welcome.Isolation == "outer-boundary" {
			instructions += " This wing trusts the outer VM/container boundary; spawned processes have the full authority of its OS user."
		}
		response.Result = map[string]any{
			"protocolVersion": version,
			"capabilities":    mcpCapabilities(version),
			"serverInfo":      map[string]any{"name": "wingthing-local", "version": s.version, "principal": s.client.Welcome.Principal, "actor": s.client.Welcome.Actor},
			"instructions":    instructions,
		}
	case "notifications/initialized", "notifications/cancelled":
		return localMCPResponse{}, false
	case "ping":
		response.Result = map[string]any{}
	case "tools/list":
		surface := control.SurfaceLocalMCP
		if s.aggregate {
			surface = control.SurfaceDirectMCP
		}
		tools := control.Tools(surface)
		if s.core {
			tools = slices.DeleteFunc(tools, func(tool control.Tool) bool { return !coreMCPTool(tool.Name) })
		}
		if grants := s.client.Welcome.Grants; grants != nil || s.client.Welcome.Tools != nil {
			filtered := tools[:0]
			for _, tool := range tools {
				if (grants == nil || grants[tool.Grant]) && (s.client.Welcome.Tools == nil || s.client.Welcome.Tools[tool.Name]) {
					filtered = append(filtered, tool)
				}
			}
			tools = filtered
		}
		response.Result = map[string]any{"tools": mcpVersionTools(tools, s.protocol.tasksEnabled())}
	case "tools/call":
		var call localMCPToolCallParams
		if err := decodeStrict(request.Params, &call); err != nil || call.Name == "" {
			message := "name is required"
			if err != nil {
				message = err.Error()
			}
			response.Error = &localMCPError{Code: -32602, Message: "invalid tools/call params: " + message}
			break
		}
		tool, known := control.Lookup(call.Name)
		if !known || !tool.Supports(control.SurfaceLocalMCP) || s.core && !coreMCPTool(call.Name) {
			response.Error = &localMCPError{Code: -32602, Message: "unknown tool: " + call.Name}
			break
		}
		arguments := call.Arguments
		if len(arguments) == 0 {
			arguments = json.RawMessage(`{}`)
		}
		var err error
		if !s.aggregate {
			arguments, err = shapeLocalArguments(tool, arguments)
		}
		if call.Task != nil && s.protocol.tasksEnabled() {
			if err != nil {
				response.Error = &localMCPError{Code: -32602, Message: err.Error()}
				break
			}
			call.Arguments = arguments
			request.Params, _ = json.Marshal(call)
			return handleMCPTaskRequest(ctx, request, s.forward, s.aggregate), len(request.ID) > 0
		}
		var data map[string]any
		isError := false
		if err == nil {
			data, isError, err = s.forward(ctx, call.Name, arguments)
			if err != nil && s.onForwardError != nil {
				s.onForwardError(err)
			}
		}
		if err != nil {
			data = control.ErrorResult(err)
			isError = true
		}
		if s.core && call.Name == "wingthing_capabilities" && !isError {
			if contract, ok := data["control_contract"].(map[string]any); ok {
				if operations, ok := contract["operations"].([]any); ok {
					contract["operations"] = slices.DeleteFunc(operations, func(operation any) bool {
						name, _ := operation.(string)
						return !coreMCPTool(name)
					})
				}
			}
		}
		response.Result = localMCPToolResult(data, isError)
	case "tasks/get", "tasks/result", "tasks/list", "tasks/cancel":
		if s.protocol.tasksEnabled() {
			return handleMCPTaskRequest(ctx, request, s.forward, s.aggregate), len(request.ID) > 0
		}
		response.Error = &localMCPError{Code: -32601, Message: "tasks require MCP 2025-11-25"}
	default:
		if len(request.ID) == 0 {
			return localMCPResponse{}, false
		}
		response.Error = &localMCPError{Code: -32601, Message: "method not found: " + request.Method}
	}
	return response, len(request.ID) > 0
}

func shapeLocalArguments(tool control.Tool, arguments json.RawMessage) (json.RawMessage, error) {
	if len(arguments) == 0 {
		arguments = json.RawMessage(`{}`)
	}
	properties, _ := tool.InputSchema["properties"].(map[string]any)
	if _, hasCWD := properties["cwd"]; !hasCWD {
		return arguments, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(arguments, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("tool arguments must be an object")
	}
	var cwd string
	if value, exists := fields["cwd"]; exists {
		if err := json.Unmarshal(value, &cwd); err != nil {
			return nil, fmt.Errorf("cwd must be a string")
		}
	}
	// This is argument shaping, not admission. The wing checks existence and policy.
	resolved, err := filepath.Abs(cwd)
	if err != nil {
		return nil, err
	}
	fields["cwd"], _ = json.Marshal(resolved)
	return json.Marshal(fields)
}

// CallLocalWingTool also lets CLI helpers use the wing's authority and runtime.
func CallLocalWingTool(ctx context.Context, dir, clientName, name string, arguments json.RawMessage) (map[string]any, error) {
	client, err := controlsocket.Dial(ctx, dir, controlsocket.Hello{Client: clientName})
	if err != nil {
		return nil, err
	}
	defer client.Close()
	result, isError, err := client.Call(ctx, name, arguments)
	if err != nil {
		if structured := control.ToolError(result); structured != nil {
			return nil, structured
		}
		return nil, err
	}
	if isError {
		if err := control.ToolError(result); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%v", result["error"])
	}
	return result, nil
}

// forward is the same operation seam used by both ordinary and task calls.
// In-memory transport fixtures can substitute it without opening a socket.
func (s *localWingProxy) forward(ctx context.Context, name string, args json.RawMessage) (map[string]any, bool, error) {
	if s.forwardTool != nil {
		return s.forwardTool(ctx, name, args)
	}
	if !s.aggregate && name != control.MCPTaskResult {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, localStdioToolTimeout(name, args, 30*time.Second))
		defer cancel()
	}
	return s.client.Call(ctx, name, args)
}

// The wing applies the requested wait and returns a tool result. Bound the
// transport separately, leaving time for dispatch and the reply.
func localStdioToolTimeout(name string, args json.RawMessage, fallback time.Duration) time.Duration {
	switch name {
	case "agent_wait", "agent_wait_any", "session_wait", "terminal_wait", "session_prompt":
		seconds := 30.0
		if name == "session_prompt" {
			seconds = 15
		}
		var request struct {
			Seconds float64 `json:"timeout_seconds"`
		}
		if json.Unmarshal(args, &request) == nil && request.Seconds > 0 {
			seconds = min(request.Seconds, 3600)
		}
		return time.Duration(seconds*float64(time.Second)) + 5*time.Second
	default:
		return fallback
	}
}
