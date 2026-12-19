package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

func smokeCodexMCP(ctx context.Context, stderr io.Writer) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	// Keep registration and trusted project settings intact. For this smoke
	// alone, tell Wingthing to require an already running local wing.
	child := exec.CommandContext(ctx, "codex", "app-server", "--listen", "stdio://",
		"-c", `mcp_servers.wingthing.env.`+mcpNoAutostartEnv+`="1"`)
	child.Dir, child.Stderr = cwd, stderr
	child.WaitDelay = time.Second
	in, err := child.StdinPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := child.StdoutPipe()
	if err != nil {
		return err
	}
	defer out.Close()
	if err := child.Start(); err != nil {
		return fmt.Errorf("start codex app-server: %w", err)
	}
	// A CLI wrapper can leave descriptors open after its process is killed.
	stopClosing := context.AfterFunc(ctx, func() {
		_ = in.Close()
		_ = out.Close()
	})
	defer stopClosing()
	defer func() {
		cancel()
		_ = child.Wait()
	}()

	encoder, decoder := json.NewEncoder(in), json.NewDecoder(out)
	var requestID int
	var startupFailure string
	call := func(method string, params map[string]any, result any) error {
		requestID++
		if err := encoder.Encode(map[string]any{"id": requestID, "method": method, "params": params}); err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		for {
			var message struct {
				ID     int             `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := decoder.Decode(&message); err != nil {
				if ctx.Err() != nil {
					err = ctx.Err()
				}
				return fmt.Errorf("codex app-server %s: %w", method, err)
			}
			if message.Method == "mcpServer/startupStatus/updated" {
				var status struct {
					Name   string `json:"name"`
					Status string `json:"status"`
					Error  string `json:"error"`
				}
				if json.Unmarshal(message.Params, &status) == nil && status.Name == "wingthing" && status.Status == "failed" {
					startupFailure = status.Error
				}
			}
			if message.Method != "" || message.ID != requestID {
				continue
			}
			if message.Error != nil {
				return fmt.Errorf("codex app-server %s: %s", method, message.Error.Message)
			}
			if err := json.Unmarshal(message.Result, result); err != nil {
				return fmt.Errorf("decode codex app-server %s: %w", method, err)
			}
			return nil
		}
	}

	var initialized map[string]any
	if err := call("initialize", map[string]any{
		"clientInfo": map[string]string{"name": "wt-mcp-install", "version": version},
	}, &initialized); err != nil {
		return err
	}
	if err := encoder.Encode(map[string]string{"method": "initialized"}); err != nil {
		return fmt.Errorf("notify codex app-server initialized: %w", err)
	}
	var thread struct {
		Thread struct{ ID string } `json:"thread"`
	}
	if err := call("thread/start", map[string]any{"cwd": cwd, "ephemeral": true}, &thread); err != nil {
		return err
	}
	threadID := thread.Thread.ID
	if threadID == "" {
		return fmt.Errorf("codex app-server thread/start returned no thread ID")
	}

	const capability = "wingthing_capabilities"
findWingthing:
	for cursor := ""; ; {
		var listing struct {
			Data []struct {
				Name          string                     `json:"name"`
				Tools         map[string]json.RawMessage `json:"tools"`
				ToolsError    string                     `json:"toolsError"`
				RuntimeStatus string                     `json:"runtimeStatus"`
			} `json:"data"`
			NextCursor string `json:"nextCursor"`
		}
		params := map[string]any{"threadId": threadID, "serverName": "wingthing"}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if err := call("mcpServerStatus/list", params, &listing); err != nil {
			return err
		}
		for _, server := range listing.Data {
			if server.Name != "wingthing" {
				continue
			}
			if _, ok := server.Tools[capability]; ok {
				break findWingthing
			}
			switch {
			case startupFailure != "":
				return fmt.Errorf("Codex listed no %s tool: Wingthing startup failed: %s", capability, startupFailure)
			case server.ToolsError != "":
				return fmt.Errorf("Codex listed no %s tool: %s", capability, server.ToolsError)
			case len(server.Tools) == 0 && server.RuntimeStatus != "":
				return fmt.Errorf("Codex listed no Wingthing tools (connection status: %s)", server.RuntimeStatus)
			default:
				return fmt.Errorf("Codex listed no %s tool for Wingthing; check project configuration", capability)
			}
		}
		if listing.NextCursor == "" {
			return fmt.Errorf("Codex listed no Wingthing server; check project configuration")
		}
		cursor = listing.NextCursor
	}

	var result struct {
		IsError           bool            `json:"isError"`
		Content           json.RawMessage `json:"content"`
		StructuredContent struct {
			ControlContract json.RawMessage `json:"control_contract"`
		} `json:"structuredContent"`
	}
	if err := call("mcpServer/tool/call", map[string]any{
		"threadId": threadID, "server": "wingthing", "tool": capability, "arguments": map[string]any{},
	}, &result); err != nil {
		return fmt.Errorf("%s: %w", capability, err)
	}
	contract := result.StructuredContent.ControlContract
	if result.IsError || len(contract) == 0 || string(contract) == "null" {
		return fmt.Errorf("%s did not return a control contract: %s", capability, result.Content)
	}
	return nil
}
