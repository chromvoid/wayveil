package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"wayveil/linux/internal/access"
	"wayveil/linux/internal/daemon"
	"wayveil/linux/internal/profile"
)

var Version = "dev"

var usage = `Usage: wayveil [--socket PATH] COMMAND

Commands:
  daemon [--state-dir DIR] [--socket PATH]  Run the system service
  gateway --uplink IFACE --dns IPV4 --status PATH
                                         Run a Linux namespace VPN gateway
  status [--json]                          Show connection and access state
  activate [LINK]                         Activate access; omit LINK to read stdin
  import FILE|-                           Import a static profile
  remove-profile                          Remove the static profile
  nodes                                   List available nodes
  select NODE                             Select a managed node
  refresh                                 Refresh managed access
  remove-access [--yes]                    Revoke and remove access
  connect                                 Start connecting
  disconnect                              Stop connecting
  version                                 Show the client version

Use 'wayveil activate' with stdin to keep invitation links out of shell history.
The socket defaults to ` + daemon.DefaultSocket + ".\n"

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, input io.Reader, output, errorOutput io.Writer) int {
	if len(args) > 0 && args[0] == "gateway" {
		return runGatewayCLI(ctx, args[1:], output, errorOutput)
	}
	socket, args, err := socketArgument(args)
	if err != nil {
		return printError(errorOutput, "invalid_arguments", "Provide one socket path with --socket PATH.")
	}
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		fmt.Fprint(output, usage)
		return 0
	}
	command, args := args[0], args[1:]
	if command == "gateway" {
		return gatewayInvalidArguments(errorOutput)
	}
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprint(output, usage)
		return 0
	}
	if command == "version" {
		if len(args) != 0 {
			return invalidArguments(errorOutput)
		}
		fmt.Fprintln(output, "wayveil", Version)
		return 0
	}
	if command == "daemon" {
		options := flag.NewFlagSet("daemon", flag.ContinueOnError)
		options.SetOutput(io.Discard)
		stateDir := options.String("state-dir", access.DefaultStateDirectory, "State directory")
		if options.Parse(args) != nil || options.NArg() != 0 || *stateDir == "" {
			return invalidArguments(errorOutput)
		}
		code, err := runDaemon(ctx, func(ctx context.Context, ready func()) int {
			if err := daemon.PrepareDirectories(*stateDir, socket); err != nil {
				return printError(errorOutput, "daemon_failed", "Could not secure the Wayveil service directories.")
			}
			lock, err := daemon.LockState(*stateDir, socket)
			if err != nil {
				return printError(errorOutput, "daemon_failed", "Another Wayveil service is running or its state directory is unavailable.")
			}
			defer lock.Close()
			if err := daemon.PrepareStateFiles(*stateDir); err != nil {
				return printError(errorOutput, "daemon_failed", "Could not secure the Wayveil service state files.")
			}
			service, err := daemon.NewService(daemon.Options{Store: access.NewStore(*stateDir), Version: Version})
			if err == nil {
				err = daemon.Serve(ctx, service, socket, daemon.ServerOptions{Ready: ready})
			}
			if err != nil {
				return printError(errorOutput, "daemon_failed", "Could not start or stop the Wayveil service.")
			}
			return 0
		})
		if err != nil {
			return printError(errorOutput, "daemon_failed", "Could not start or stop the Wayveil service.")
		}
		return code
	}

	method := ""
	params := any(struct{}{})
	message := ""
	jsonStatus := false
	switch command {
	case "status":
		if len(args) == 1 && args[0] == "--json" {
			jsonStatus = true
		} else if len(args) != 0 {
			return invalidArguments(errorOutput)
		}
		method = "status"
	case "nodes":
		if len(args) != 0 {
			return invalidArguments(errorOutput)
		}
		method = "status"
	case "activate":
		if len(args) > 1 {
			return invalidArguments(errorOutput)
		}
		text := ""
		if len(args) == 1 {
			text = args[0]
		} else {
			data, err := io.ReadAll(io.LimitReader(input, 2049))
			if err != nil {
				return printError(errorOutput, "input_error", "Could not read the invitation from stdin.")
			}
			text = string(data)
		}
		method, params, message = "activate", map[string]string{"text": strings.TrimSpace(text)}, "Access activated."
	case "import":
		if len(args) != 1 {
			return invalidArguments(errorOutput)
		}
		reader := input
		if args[0] != "-" {
			file, err := os.Open(args[0])
			if err != nil {
				return printError(errorOutput, "input_error", "Could not open the profile file.")
			}
			defer file.Close()
			reader = file
		}
		data, err := io.ReadAll(io.LimitReader(reader, profile.MaximumLength+1))
		if err != nil {
			return printError(errorOutput, "input_error", "Could not read the profile input.")
		}
		if len(data) > profile.MaximumLength {
			return printError(errorOutput, "too_large", "The profile is too large.")
		}
		method, params, message = "import_profile", map[string]string{"text": string(data)}, "Profile imported."
	case "select":
		if len(args) != 1 {
			return invalidArguments(errorOutput)
		}
		method, params, message = "select", map[string]string{"node": args[0]}, "Node selected."
	case "remove-access":
		yes := len(args) == 1 && args[0] == "--yes"
		if len(args) != 0 && !yes {
			return invalidArguments(errorOutput)
		}
		if !yes {
			fmt.Fprint(errorOutput, "Revoke and remove this device's access? [y/N] ")
			line, err := bufio.NewReader(io.LimitReader(input, 4096)).ReadString('\n')
			if err != nil && !errors.Is(err, io.EOF) {
				return printError(errorOutput, "input_error", "Could not read confirmation.")
			}
			answer := strings.ToLower(strings.TrimSpace(line))
			if answer != "y" && answer != "yes" {
				return printError(errorOutput, "cancelled", "Access removal cancelled.")
			}
		}
		method, message = "remove_access", "Access removed."
	case "remove-profile", "refresh", "connect", "disconnect":
		if len(args) != 0 {
			return invalidArguments(errorOutput)
		}
		switch command {
		case "remove-profile":
			method, message = "remove_profile", "Profile removed."
		case "refresh":
			method, message = "refresh", "Access refreshed."
		case "connect":
			method, message = "connect", "Connection requested."
		case "disconnect":
			method, message = "disconnect", "Disconnected."
		}
	default:
		return printError(errorOutput, "unknown_command", "Unknown command. Run wayveil --help for usage.")
	}

	var result json.RawMessage
	if err := daemon.Call(ctx, socket, method, params, &result); err != nil {
		var rpcError *daemon.RPCError
		if errors.As(err, &rpcError) {
			return printError(errorOutput, rpcError.Code, rpcError.Message)
		}
		return printError(errorOutput, "daemon_unavailable", "Could not communicate with the Wayveil service.")
	}
	if command == "status" && jsonStatus {
		fmt.Fprintln(output, string(result))
		return 0
	}
	if command == "status" || command == "nodes" {
		var state daemon.State
		if json.Unmarshal(result, &state) != nil {
			return printError(errorOutput, "invalid_response", "The service returned an invalid state.")
		}
		if command == "nodes" {
			printNodes(output, state)
		} else {
			printStatus(output, state)
		}
		return 0
	}
	fmt.Fprintln(output, message)
	return 0
}

func invalidArguments(output io.Writer) int {
	return printError(output, "invalid_arguments", "Invalid arguments. Run wayveil --help for usage.")
}

func printError(output io.Writer, code, message string) int {
	fmt.Fprintf(output, "%s: %s\n", code, message)
	return 1
}

func socketArgument(args []string) (string, []string, error) {
	socket := daemon.DefaultSocket
	remaining := make([]string, 0, len(args))
	found := false
	for i := 0; i < len(args); i++ {
		if args[i] == "--socket" || strings.HasPrefix(args[i], "--socket=") {
			if found {
				return "", nil, errors.New("Duplicate socket option.")
			}
			found = true
			if args[i] == "--socket" {
				i++
				if i >= len(args) {
					return "", nil, errors.New("Missing socket path.")
				}
				socket = args[i]
			} else {
				socket = strings.TrimPrefix(args[i], "--socket=")
			}
			if socket == "" {
				return "", nil, errors.New("Missing socket path.")
			}
		} else {
			remaining = append(remaining, args[i])
		}
	}
	return socket, remaining, nil
}

func printStatus(output io.Writer, state daemon.State) {
	fmt.Fprintf(output, "State: %s\nMode: %s\n", state.Phase, state.Mode)
	if state.Error != nil {
		fmt.Fprintln(output, "Error:", *state.Error)
	}
	if state.Profile != nil {
		fmt.Fprintf(output, "Profile: %s (%s)\n", state.Profile.Name, state.Profile.Server)
	}
	if state.Access.Pending {
		fmt.Fprintln(output, "Access: pending")
	} else if state.Access.Activated {
		fmt.Fprintln(output, "Access: activated")
	}
	if state.AccessError != nil {
		fmt.Fprintln(output, "Access error:", *state.AccessError)
	}
	if state.SelectedNode != "" {
		fmt.Fprintln(output, "Selected node:", state.SelectedNode)
	}
	fmt.Fprintf(output, "Traffic: tx %d bytes, rx %d bytes\n", state.Stats.TX, state.Stats.RX)
	if state.Stats.ActiveEndpoint != nil {
		fmt.Fprintln(output, "Active endpoint:", *state.Stats.ActiveEndpoint)
	}
}

func printNodes(output io.Writer, state daemon.State) {
	if state.Catalog == nil || len(state.Catalog.Nodes) == 0 {
		fmt.Fprintln(output, "No nodes available.")
		return
	}
	fmt.Fprintln(output, state.Catalog.Label)
	fmt.Fprintln(output, "  ID\tNAME\tLOCATION\tMBPS\tSTATE")
	for _, node := range state.Catalog.Nodes {
		selected, ready := " ", "pending"
		if node.ID == state.SelectedNode {
			selected = "*"
		}
		if node.Ready {
			ready = "ready"
		}
		fmt.Fprintf(output, "%s %s\t%s\t%s\t%d\t%s\n", selected, node.ID, node.Name, node.Location, node.PortMbps, ready)
	}
}
