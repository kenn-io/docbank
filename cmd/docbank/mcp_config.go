package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/kit/agentmcp"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonserver"
	"go.kenn.io/docbank/internal/home"
	docmcp "go.kenn.io/docbank/internal/mcp"
)

func newMCPConfigCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Print MCP client configuration",
		Long: "Print client configuration without editing client files.\n" +
			"For automatic setup, run docbank agent setup.",
		Example: `  docbank mcp config --client claude-code
  docbank mcp config --client codex --allow-processing`,
		Args: cobra.NoArgs,
	}
	var client string
	cmd.Flags().StringVar(&client, "client", "", "claude-code or codex (required)")
	_ = cmd.MarkFlagRequired("client")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		agent := agentmcp.AgentClaude
		switch client {
		case "claude-code":
		case "codex":
			agent = agentmcp.AgentCodex
		default:
			return usageError(errors.New("--client must be claude-code or codex"))
		}
		var extraArgs []string
		cmd.InheritedFlags().VisitAll(func(flag *pflag.Flag) {
			if strings.HasPrefix(flag.Name, "allow-") && flag.Value.String() == "true" {
				extraArgs = append(extraArgs, "--"+flag.Name)
			}
		})
		server, err := mcpConfigServer(agent, mcpTransport, mcpListen, extraArgs)
		if err != nil {
			return err
		}
		data, err := agentmcp.MarshalConfig(agent, "docbank", server)
		if err != nil {
			return fmt.Errorf("rendering MCP configuration: %w", err)
		}
		if agent == agentmcp.AgentCodex {
			data = append([]byte("# Run once first: codex features enable mcp_2026_07_28 (or run docbank agent setup). Codex then shows an under-development feature notice each session.\n"), data...)
		}
		if _, err := cmd.OutOrStdout().Write(data); err != nil {
			return fmt.Errorf("writing MCP configuration: %w", err)
		}
		return nil
	}
	return cmd
}

func mcpConfigServer(agent agentmcp.Agent, transport, listen string, extraArgs []string) (agentmcp.Server, error) {
	if err := validateMCPCommandOptions(transport, listen); err != nil {
		return agentmcp.Server{}, err
	}
	layout, err := home.Resolve()
	if err != nil {
		return agentmcp.Server{}, err
	}
	args := append([]string{"mcp", "--transport", "stdio"}, extraArgs...)
	if transport == "http" && len(args) > 3 {
		return agentmcp.Server{}, usageError(errors.New("--allow-* flags belong on the HTTP listener's startup command"))
	}
	if transport == "http" {
		host, port, _ := net.SplitHostPort(listen)
		if strings.TrimLeft(port, "0") == "" {
			return agentmcp.Server{}, usageError(errors.New("--listen requires a nonzero port for client configuration"))
		}
		if ip := net.ParseIP(host); ip.IsUnspecified() {
			host = "::1"
			if ip.To4() != nil {
				host = "127.0.0.1"
			}
		}
		cfg, err := config.LoadMCPHTTP(layout.Root)
		if err != nil {
			return agentmcp.Server{}, err
		}
		variable, err := daemonserver.MCPHTTPCredentialVariable(cfg)
		if errors.Is(err, daemonserver.ErrMCPHTTPCredentialUnset) {
			variable = "DOCBANK_MCP_HTTP_TOKEN"
		} else if err != nil {
			return agentmcp.Server{}, err
		}
		return agentmcp.Server{Transport: agentmcp.TransportHTTP, URL: "http://" + net.JoinHostPort(host, port) + daemonserver.MCPHTTPPath, BearerTokenEnvVar: variable}, nil
	}
	command, err := exec.LookPath(os.Args[0])
	if err != nil && !errors.Is(err, exec.ErrDot) {
		return agentmcp.Server{}, fmt.Errorf("resolving Docbank executable: %w", err)
	}
	command, err = filepath.Abs(command)
	if err != nil {
		return agentmcp.Server{}, fmt.Errorf("resolving Docbank launch path: %w", err)
	}
	env := map[string]string{"DOCBANK_HOME": layout.Root}
	if agent == agentmcp.AgentCodex {
		env["CODEX_MCP_PROTOCOL_VERSION"] = docmcp.ProtocolVersion
	}
	return agentmcp.Server{Command: command, Args: args, Env: env}, nil
}

func init() {
	mcpCmd.AddCommand(newMCPConfigCommand())
}
