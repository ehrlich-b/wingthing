package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/ehrlich-b/wingthing/internal/cmdutil"
	"github.com/ehrlich-b/wingthing/internal/config"
	"github.com/ehrlich-b/wingthing/internal/controlsocket"
	"github.com/ehrlich-b/wingthing/internal/egg"
	pb "github.com/ehrlich-b/wingthing/internal/egg/pb"
	"github.com/ehrlich-b/wingthing/internal/eggclient"
	"github.com/ehrlich-b/wingthing/internal/localmcp"
	"github.com/ehrlich-b/wingthing/internal/sshcontrol"
	"path/filepath"

	remotepkg "github.com/ehrlich-b/wingthing/internal/remote"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func attachCmd() *cobra.Command {
	var selectFlag bool
	var jsonFlag bool
	var readOnlyFlag, takeoverFlag bool
	var streamFlag bool
	var profileFlag string

	cmd := &cobra.Command{
		Use:   "attach [session]",
		Short: "Attach this terminal to a running egg session",
		Long: "Attach the current terminal to a persistent egg session, through the wing when one is running. " +
			"Use NAME:SESSION for a configured SSH remote, or a plain SESSION for a local session. " +
			"Use --remote with an SSH host from ~/.ssh/config to attach without opening the web app.\n\n" +
			"Detach without stopping the session with Ctrl+B, then Q. Send a literal Ctrl+B with Ctrl+B twice.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var sessionID string
			if len(args) == 1 {
				sessionID = args[0]
			}

			if selectFlag && jsonFlag {
				return errors.New("--select and --json are mutually exclusive")
			}
			if sessionID != "" && jsonFlag {
				return errors.New("--json lists sessions and cannot be used with a session")
			}
			remoteName, remoteSession, err := parseRemoteSession(sessionID)
			if err != nil {
				return err
			}
			pinnedProfile := cmd.Flags().Changed("remote-profile")
			if pinnedProfile && remoteName == "" {
				return errors.New("remote profile requires a qualified session")
			}

			dir, err := config.StateDir()
			if err != nil {
				return err
			}
			if streamFlag {
				if sessionID != "" || remoteName != "" || selectFlag || jsonFlag || readOnlyFlag || takeoverFlag {
					return errors.New("attachment stream takes only a framed request")
				}
				return eggclient.ServeAttachmentIO(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), func(ctx context.Context, request eggclient.AttachmentRequest) (eggclient.SessionStream, error) {
					a := request.Options
					stream, _, err := controlsocket.DialAttachment(ctx, dir, controlsocket.Hello{Client: os.Getenv("WT_MCP_CLIENT"), Attach: &controlsocket.Attachment{Session: request.Session, Exact: request.Exact, NativeTerminal: a.NativeTerminal, ReadOnly: a.ReadOnly, Takeover: a.Takeover, Rows: a.Rows, Cols: a.Cols}})
					if err == nil {
						return stream, nil
					}
					if !standaloneAttachAvailable(err, os.Getenv("WT_MCP_CLIENT")) || controlsocket.ExpectedWingID(ctx) != "" {
						return nil, err
					}
					resolved, err := eggclient.ResolveLifecycleSession(&config.Config{Dir: dir}, request.Session)
					if err != nil {
						return nil, err
					}
					if request.Exact && resolved.ID != request.Session {
						return nil, errors.New("attachment requires the exact full session ID")
					}
					if _, alive := eggclient.ReadAliveEggPID(filepath.Join(dir, "eggs", resolved.ID)); request.Exact && !alive {
						data, _ := os.ReadFile(filepath.Join(dir, "eggs", resolved.ID, "lifecycle.jsonl"))
						if code, ok := eggclient.ConfirmedSessionExit(data); ok {
							return &exitedAttachStream{id: resolved.ID, code: code}, nil
						}
					}
					resolved, client, err := eggclient.OpenLocalEgg(ctx, &config.Config{Dir: dir}, resolved.ID)
					if err != nil {
						return nil, err
					}
					a.Claim, a.Owner = !a.ReadOnly, "cli"
					attached, err := client.AttachSessionWithOptions(ctx, resolved.ID, a)
					if err != nil {
						client.Close()
						return nil, err
					}
					return &ownedAttachStream{SessionStream: attached, client: client}, nil
				})
			}
			if sessionID == "coordinator" && controlsocket.ExpectedWingID(cmd.Context()) == "" && remoteName == "" && os.Getenv("WT_MCP_CLIENT") == "" {
				rows, err := eggclient.DiscoverMachineSessions(version, cmd.Context(), &config.Config{Dir: dir}, remotepkg.Streams(cmd.Context()))
				if err != nil {
					return err
				}
				selected, found, err := pinnedCoordinator(rows)
				if err != nil {
					return err
				}
				if found {
					sessionID, remoteSession = selected.ID, selected.ID
					if selected.Machine != "local" {
						remoteName = selected.Machine
					}
				}
			}
			if remoteName != "" {
				if controlsocket.ExpectedWingID(cmd.Context()) != "" {
					return errors.New("verified attachment cannot change receiving wing")
				}
				var remote config.Remote
				if pinnedProfile {
					err = json.Unmarshal([]byte(profileFlag), &remote)
				} else {
					remote, err = remotepkg.ConfiguredRemote(dir, remoteName)
				}
				if err != nil {
					return err
				}
				streams := remotepkg.Streams(cmd.Context())
				detached, err := eggclient.AttachRemoteIO(cmd.Context(), remote, remoteSession, streams.In, streams.Out, cmd.ErrOrStderr(), egg.AttachOptions{ReadOnly: readOnlyFlag, Takeover: takeoverFlag}, sshcontrol.Transport{SSHPath: streams.SSHPath}, pinnedProfile)
				if detached {
					fmt.Fprintf(cmd.ErrOrStderr(), "\r\n[detached from %s:%s]\r\n", remoteName, remoteSession)
				}
				var lost *eggclient.AttachConnectionError
				if errors.As(err, &lost) && cmd.Context().Err() == nil {
					if lost.SessionID != "" {
						remoteSession = lost.SessionID
					}
					remoteArgs := []string{"attach"}
					if readOnlyFlag {
						remoteArgs = append(remoteArgs, "--read-only")
					}
					profileArgs := append(append([]string(nil), remoteArgs...), "--", remoteName+":"+remoteSession)
					remoteArgs = append(remoteArgs, "--", remoteSession)
					reconnectArgs := append(remotepkg.ProfileArgs(remote), remoteArgs...)
					fmt.Fprintf(cmd.ErrOrStderr(), "Connection to %s (%s) ended; session outcome unknown. Reconnect: %s\nPinned route: %s\n", remoteName, remote.SSHTarget, attachReconnectCommand(dir, profileArgs), attachReconnectCommand(dir, reconnectArgs))
					return &cmdutil.CommandExitError{Code: 255, Message: err.Error()}
				}
				return err
			}
			clientName := os.Getenv("WT_MCP_CLIENT")
			if sessionID == "" {
				sessions, err := attachSessions(cmd.Context(), dir, clientName)
				if err != nil {
					return err
				}
				if !selectFlag {
					return writeLocalSessions(cmd.OutOrStdout(), sessions, jsonFlag)
				}
				selected, selectErr := selectSession(sessions)
				if selectErr != nil {
					return selectErr
				}
				sessionID = selected.ID
			}

			options := egg.AttachOptions{ReadOnly: readOnlyFlag, Takeover: takeoverFlag}
			ctx := eggclient.WithAttachDiagnostics(cmd.Context(), cmd.ErrOrStderr())
			detached, err := localmcp.AttachWingIO(ctx, dir, clientName, sessionID, cmd.InOrStdin(), cmd.OutOrStdout(), options)
			if standaloneAttachAvailable(err, clientName) && controlsocket.ExpectedWingID(cmd.Context()) == "" {
				options.Claim, options.Owner = !readOnlyFlag, "cli"
				detached, err = eggclient.AttachLocalIO(ctx, &config.Config{Dir: dir}, sessionID, cmd.InOrStdin(), cmd.OutOrStdout(), options)
			}
			if detached {
				fmt.Fprintf(cmd.ErrOrStderr(), "\r\n[detached from %s]\r\n", sessionID)
			}
			var lost *eggclient.AttachConnectionError
			if errors.As(err, &lost) && cmd.Context().Err() == nil {
				if lost.SessionID != "" {
					sessionID = lost.SessionID
				}
				args := []string{"attach"}
				if readOnlyFlag {
					args = append(args, "--read-only")
				}
				// Retrying never repeats a takeover or any uncertain input.
				args = append(args, "--", sessionID)
				fmt.Fprintf(cmd.ErrOrStderr(), "Reconnect: %s\n", attachReconnectCommand(dir, args))
				return &cmdutil.CommandExitError{Code: 255, Message: err.Error()}
			}
			// Preserve the CLI's ordinary failure status for confirmed provider
			// exits, including provider code 255. Status 255 here is reserved
			// for an unknown attachment outcome carried back over SSH.
			return err
		},
	}

	cmd.Flags().BoolVar(&streamFlag, "attachment-stream", false, "internal framed attachment")
	_ = cmd.Flags().MarkHidden("attachment-stream")
	cmd.Flags().StringVar(&profileFlag, "remote-profile", "", "internal saved route for this attachment")
	_ = cmd.Flags().MarkHidden("remote-profile")
	cmd.Flags().BoolVarP(&selectFlag, "select", "s", false, "choose a session interactively")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "print active sessions as JSON")
	cmd.Flags().BoolVar(&readOnlyFlag, "read-only", false, "observe output without writing or resizing")
	cmd.Flags().BoolVar(&takeoverFlag, "takeover", false, "explicitly take input control from another attachment (preview)")
	cmd.MarkFlagsMutuallyExclusive("read-only", "takeover")
	return cmd
}

// SSH may be killed before it restores its own raw terminal. This outer
// snapshot belongs to the local attachment and also covers failed startup.
func runRemoteAttachment(ctx context.Context, invocation remotepkg.Invocation, streams remotepkg.IO) (err error) {
	input, inOK := streams.In.(*os.File)
	output, outOK := streams.Out.(*os.File)
	if invocation.AllocateTTY && inOK && outOK && term.IsTerminal(int(input.Fd())) && term.IsTerminal(int(output.Fd())) {
		streams.RunCommand = func(command *exec.Cmd) error {
			return eggclient.RunTerminalCommand(ctx, command)
		}
		if streams.ErrOut != nil {
			_, _ = io.WriteString(streams.ErrOut, "[remote attachment; Ctrl+B then q detaches; Ctrl+B twice sends Ctrl+B]\n")
		}
	}
	return remotepkg.RunRemoteInvocation(ctx, invocation, streams)
}

// Standalone terminals predate wing control and survive without a daemon.
// A wing's policy/handshake refusal must never fall back to direct egg access,
// and a named client explicitly selects the wing's authority contract.
func standaloneAttachAvailable(err error, clientName string) bool {
	var lost *eggclient.AttachConnectionError
	if errors.As(err, &lost) {
		return false
	}
	return clientName == "" && (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED))
}

func attachReconnectCommand(dir string, args []string) string {
	executable, err := os.Executable()
	if err != nil {
		executable = config.BinaryName()
	}
	quoted := []string{remotepkg.ShellQuote(executable)}
	flags := true
	for _, arg := range args {
		// Taking control always needs a new, explicit decision.
		if !flags || arg != "--takeover" {
			quoted = append(quoted, remotepkg.ShellQuote(arg))
		}
		if arg == "--" {
			flags = false
		}
	}
	prefix := "WINGTHING_DIR=" + remotepkg.ShellQuote(dir) + " WINGTHING_PREVIEW_DIR=" + remotepkg.ShellQuote(dir) + " "
	if client := os.Getenv("WT_MCP_CLIENT"); client != "" {
		prefix += "WT_MCP_CLIENT=" + remotepkg.ShellQuote(client) + " "
	}
	return prefix + strings.Join(quoted, " ")
}

func attachSessions(ctx context.Context, dir, clientName string) ([]eggclient.LocalSession, error) {
	result, err := localmcp.CallLocalWingTool(ctx, dir, clientName, "terminal_list", json.RawMessage(`{}`))
	if standaloneAttachAvailable(err, clientName) && controlsocket.ExpectedWingID(ctx) == "" {
		return eggclient.DiscoverActiveSessions(ctx, &config.Config{Dir: dir})
	}
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(result["sessions"])
	if err != nil {
		return nil, err
	}
	var sessions []eggclient.LocalSession
	err = json.Unmarshal(data, &sessions)
	return sessions, err
}

type ownedAttachStream struct {
	eggclient.SessionStream
	client *egg.Client
}

func (s *ownedAttachStream) Close() error { return s.client.Close() }

type exitedAttachStream struct {
	id   string
	code int
}

func (s *exitedAttachStream) Send(*pb.SessionMsg) error { return errors.New("session already exited") }
func (s *exitedAttachStream) Recv() (*pb.SessionMsg, error) {
	return &pb.SessionMsg{SessionId: s.id, Payload: &pb.SessionMsg_ExitCode{ExitCode: int32(s.code)}}, nil
}
