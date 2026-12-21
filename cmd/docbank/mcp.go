package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	kitlogging "go.kenn.io/kit/logging"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/home"
	docmcp "go.kenn.io/docbank/internal/mcp"
)

var (
	mcpTransport          string
	mcpListen             string
	mcpAllowedHosts       []string
	mcpAllowProcessing    bool
	mcpAllowPackageWrites bool
	mcpAllowPhotoEdits    bool
	mcpAllowExportWrites  bool
	mcpAllowReportWrites  bool
	mcpAllowKataWrites    bool
)

var mcpCmd = &cobra.Command{
	Example: `  docbank mcp
  docbank mcp --transport http --listen 127.0.0.1:8765`,
	Long: `Runs a Model Context Protocol server for the selected vault (DOCBANK_HOME),
read-only by default; --allow-* flags expose specific write tools.
stdio (default): one JSON-RPC message per line on stdin/stdout; logs on stderr.
Client config: docbank mcp config --client claude-code|codex
http: needs --listen 127.0.0.1:<port> and, in config.toml, [mcp.http]
credential_binding = "credential:NAME" naming a [credential_bindings.NAME]
whose environment_variable holds the bearer token.`,
	GroupID: groupInterfaces,
	Use:     "mcp",
	Short:   "Serve the local vault over Model Context Protocol",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMCP(cmd)
	},
}

func runMCP(cmd *cobra.Command) (retErr error) {
	if err := config.ValidateAllowedHosts(mcpAllowedHosts); err != nil {
		return err
	}
	if mcpTransport != "http" && len(mcpAllowedHosts) > 0 {
		return errors.New("--allowed-host is only valid with --transport http")
	}
	if err := validateMCPCommandOptions(mcpTransport, mcpListen); err != nil {
		return err
	}
	logger, loggingResult, err := kitlogging.NewLogger(kitlogging.Options{
		Stderr: cmd.ErrOrStderr(), EnvLevelVar: "DOCBANK_LOG_LEVEL",
	})
	if err != nil {
		return errors.New("building MCP diagnostics logger")
	}
	defer func() { retErr = errors.Join(retErr, loggingResult.Close()) }()
	ctx, cancel := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	serverOptions := docmcp.ServerOptions{
		AllowProcessing: mcpAllowProcessing, AllowPackageWrites: mcpAllowPackageWrites,
		AllowPhotoEdits: mcpAllowPhotoEdits, AllowExportWrites: mcpAllowExportWrites,
		AllowReportWrites: mcpAllowReportWrites, AllowKataWrites: mcpAllowKataWrites, Logger: logger,
	}
	switch mcpTransport {
	case "stdio":
		server := docmcp.NewServerWithOptions(serverOptions)
		input, ok := cmd.InOrStdin().(*os.File)
		if !ok {
			return errors.New("MCP stdio requires a file input")
		}
		output, ok := cmd.OutOrStdout().(*os.File)
		if !ok {
			return errors.New("MCP stdio requires a file output")
		}
		ownedInput, restoreInput, err := duplicateMCPStdio(input)
		if err != nil {
			return errors.New("opening MCP stdio input")
		}
		defer restoreInput()
		defer func() { _ = ownedInput.Close() }()
		ownedOutput, restoreOutput, err := duplicateMCPStdio(output)
		if err != nil {
			return errors.New("opening MCP stdio output")
		}
		defer restoreOutput()
		defer func() { _ = ownedOutput.Close() }()
		return docmcp.ServeStdio(ctx, server, ownedInput, ownedOutput, logger)
	case "http":
		layout, err := home.Resolve()
		if err != nil {
			return err
		}
		cfg, token, err := loadMCPHTTPConfig(layout.Root)
		if err != nil {
			return err
		}
		host, _, err := net.SplitHostPort(mcpListen)
		if err != nil {
			return fmt.Errorf("splitting MCP HTTP listen address: %w", err)
		}
		allowedHosts := append(append([]string(nil), cfg.MCP.HTTP.AllowedHosts...), mcpAllowedHosts...)
		serverOptions.DisableHostedVaults = !docmcp.LocalOnlyHTTP(host, allowedHosts, cfg.MCP.HTTP.PublicOrigin)
		server := docmcp.NewServerWithOptions(serverOptions)
		return docmcp.ServeHTTP(ctx, server, mcpListen, docmcp.HTTPOptions{
			BearerToken: token, Logger: logger,
			PublicOrigin: cfg.MCP.HTTP.PublicOrigin,
			AllowedHosts: allowedHosts,
		})
	default:
		panic("validated MCP transport became invalid")
	}
}

func validateMCPCommandOptions(transport, listen string) error {
	switch transport {
	case "stdio":
		if listen != "" {
			return errors.New("--listen is only valid with --transport http")
		}
		return nil
	case "http":
		if listen == "" {
			return errors.New("--listen is required with --transport http")
		}
		return docmcp.ValidateHTTPListenAddress(listen)
	default:
		return errors.New("--transport must be stdio or http")
	}
}

// errMCPHTTPCredentialUnset and errMCPHTTPCredentialUnavailable mark
// configurations that select no inbound bearer.
var (
	errMCPHTTPCredentialUnset       = errors.New("[mcp.http] credential_binding is required for HTTP")
	errMCPHTTPCredentialUnavailable = errors.New("MCP HTTP credential is unavailable")
	errMCPHTTPCredentialNamedKey    = errors.New("MCP HTTP credential must differ from client API keys")
)

// loadMCPHTTPConfig reads MCP HTTP policy and resolves the bearer from its
// selected named binding, independently of daemon startup policy. A bearer
// that is also a named API key would let an MCP client skip the tool limits
// and call the daemon directly, so it is refused here.
func loadMCPHTTPConfig(root string) (config.Config, string, error) {
	cfg, err := config.LoadMCPHTTP(root)
	if err != nil {
		return config.Config{}, "", err
	}
	token, err := resolveMCPHTTPBearer(cfg)
	if err != nil {
		return config.Config{}, "", err
	}
	if _, err := cfg.ResolveClientKeys(root); err != nil {
		return config.Config{}, "", err
	}
	if cfg.Server.ClientName(token) != "" {
		return config.Config{}, "", errMCPHTTPCredentialNamedKey
	}
	return cfg, token, nil
}

// resolveMCPHTTPBearer reads the bearer named by an already validated config.
func resolveMCPHTTPBearer(cfg config.Config) (string, error) {
	variable, err := mcpHTTPCredentialVariable(cfg)
	if err != nil {
		return "", err
	}
	token, selected, err := config.EnvironmentSecret(variable)
	if err != nil {
		return "", err
	}
	if !selected {
		return "", errMCPHTTPCredentialUnavailable
	}
	if !docmcp.ValidHTTPBearerToken(token) {
		return "", errors.New("MCP HTTP credential is invalid")
	}
	return token, nil
}

func mcpHTTPCredentialVariable(cfg config.Config) (string, error) {
	reference := cfg.MCP.HTTP.CredentialBinding
	if reference == "" {
		return "", errMCPHTTPCredentialUnset
	}
	name := strings.TrimPrefix(reference, "credential:")
	binding, ok := cfg.CredentialBindings[name]
	if !ok {
		return "", errors.New("MCP HTTP credential binding is not configured")
	}
	return binding.EnvironmentVariable, nil
}

func init() {
	mcpCmd.PersistentFlags().StringVar(&mcpTransport, "transport", "stdio", "transport: stdio or http")
	mcpCmd.PersistentFlags().StringVar(&mcpListen, "listen", "", "explicit IP and port for authenticated HTTP (plain HTTP requires a trusted network)")
	mcpCmd.Flags().StringSliceVar(&mcpAllowedHosts, "allowed-host", nil, "additional HTTP Host values, optionally with ports (repeatable)")
	mcpCmd.PersistentFlags().BoolVar(&mcpAllowProcessing, "allow-processing", false,
		"expose guarded start_processing (still requires prior operator consent)")
	mcpCmd.PersistentFlags().BoolVar(&mcpAllowPackageWrites, "allow-package-writes", false,
		"allow load-file preflight, import, custodian writes, Bates exports, recipient ZIPs, PDF preparation, mask resolution, unnumbered PDF delivery, and numbered PDF publication")
	mcpCmd.PersistentFlags().BoolVar(&mcpAllowPhotoEdits, "allow-photo-edits", false,
		"expose guarded photo asset mutations")
	mcpCmd.PersistentFlags().BoolVar(&mcpAllowExportWrites, "allow-export-writes", false,
		"allow native export preview, start, cancel, local download, and explicit release")
	mcpCmd.PersistentFlags().BoolVar(&mcpAllowReportWrites, "allow-report-writes", false,
		"allow frozen report creation, reviewed revisions, verified downloads, and explicit release")
	mcpCmd.PersistentFlags().BoolVar(&mcpAllowKataWrites, "allow-kata-writes", false,
		"allow quoting exact verified Docbank passages into Kata issues")
	rootCmd.AddCommand(mcpCmd)
}
