package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentmcp"
	"go.kenn.io/kit/agentsetup"
	"go.kenn.io/kit/cliflag"
	"go.kenn.io/kit/clisearch"
)

const codexFeature = "mcp_2026_07_28"
const codexEnable = "codex features enable " + codexFeature

// codexOffStep also covers a trusted project that disables the feature, which codexEnable cannot override.
const codexOffStep = codexEnable + "; set true in project .codex/config.toml [features]"

func newAgentSetupCommand() *cobra.Command {
	cmd := agentsetup.NewCommand(agentsetup.Options{
		SetupCommand: "docbank agent setup",
		Items: func(agent string) ([]agentsetup.Item, error) {
			server, err := mcpConfigServer(agentmcp.Agent(agent), "stdio", "", nil)
			if err != nil {
				return nil, err
			}
			item := agentsetup.MCP(agent, "docbank", server)
			if agent != "codex" {
				return []agentsetup.Item{item}, nil
			}
			return []agentsetup.Item{codexFeatureItem(), item}, nil
		},
	})
	run := cmd.RunE
	cmd.RunE = func(c *cobra.Command, args []string) error {
		// The kit command detects every agent when the list is empty; refuse
		// that only where setup would write to them.
		check, _ := c.Flags().GetBool("check")
		printOnly, _ := c.Flags().GetBool("print")
		if !check && !printOnly {
			if err := cliflag.RejectBlank(c, "agent"); err != nil {
				return usageError(err)
			}
		}
		if err := resolveSetupAgents(c.Flags()); err != nil {
			return usageError(err)
		}
		err := run(c, args)
		if err != nil && strings.Contains(err.Error(), "no supported agent") {
			err = withHint(err, "install Claude Code or Codex, or pass --agent")
		}
		return err
	}
	cmd.Flags().Lookup("agent").Usage = "claude (or claude-code), codex or another supported MCP client (repeatable)"
	cmd.Flags().Lookup("json").Usage = "print JSON to stdout"
	clisearch.SetKeywords(cmd, "connect Claude Code and Codex to docbank")
	cmd.Example = "  docbank agent setup\n  docbank agent setup --agent codex --check"
	return cmd
}

// resolveSetupAgents accepts the "claude-code" spelling that mcp config uses
// and refuses names the kit command would report on without setting up.
func resolveSetupAgents(flags *pflag.FlagSet) error {
	names, err := flags.GetStringSlice("agent")
	if err != nil {
		return fmt.Errorf("reading --agent: %w", err)
	}
	for i, name := range names {
		if strings.EqualFold(strings.TrimSpace(name), "claude-code") {
			names[i] = string(agentmcp.AgentClaude)
		} else if _, err := agentmcp.ParseAgent(name); err != nil {
			valid := []string{"claude-code"}
			for _, profile := range agentmcp.Profiles() {
				valid = append(valid, string(profile.Agent))
			}
			return fmt.Errorf("unknown --agent %q; use one of %s", name, strings.Join(valid, ", "))
		}
	}
	if value, ok := flags.Lookup("agent").Value.(pflag.SliceValue); ok && len(names) > 0 {
		if err := value.Replace(names); err != nil {
			return fmt.Errorf("setting --agent: %w", err)
		}
	}
	return nil
}

// codexCommand runs in dir; an empty dir keeps the current project's settings in effect.
func codexCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "codex", args...) //nolint:gosec // Callers supply fixed Codex feature commands.
	cmd.Dir = dir
	return cmd
}

func codexFeatureItem() agentsetup.Item {
	probe := func(ctx context.Context, dir string) (agentsetup.Status, bool) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		output, err := codexCommand(ctx, dir, "features", "list").CombinedOutput()
		if err != nil {
			return agentsetup.Status{State: agentsetup.StateUnknown, Reason: fmt.Sprintf("checking Codex features: %v: %s", err, bytes.TrimSpace(output)), NextStep: "install Codex or fix its setup, then run " + codexEnable}, false
		}
		for line := range strings.SplitSeq(string(output), "\n") {
			if fields := strings.Fields(line); len(fields) > 0 && fields[0] == codexFeature {
				switch fields[len(fields)-1] {
				case "true":
					return agentsetup.Status{State: agentsetup.StateOK, Reason: "on; Codex shows an under-development feature notice each session"}, false
				case "false":
					return agentsetup.Status{State: agentsetup.StateFailed, Reason: "off", NextStep: codexOffStep}, true
				}
				return agentsetup.Status{State: agentsetup.StateUnknown, Reason: "cannot parse Codex feature state", NextStep: codexEnable}, false
			}
		}
		return agentsetup.Status{State: agentsetup.StateFailed, Reason: "this Codex has no mcp_2026_07_28 feature", NextStep: "upgrade Codex to 0.164.0 or later"}, false
	}
	return agentsetup.Item{
		Name: codexFeature + " feature",
		Check: func(ctx context.Context) (agentsetup.Status, error) {
			status, _ := probe(ctx, "")
			return status, nil
		},
		Install: func(ctx context.Context) error {
			home, _ := os.UserHomeDir()
			if _, off := probe(ctx, home); !off {
				return nil
			}
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			output, err := codexCommand(ctx, home, "features", "enable", codexFeature).CombinedOutput()
			if err != nil {
				return fmt.Errorf("enabling Codex feature: %w: %s", err, strings.TrimSpace(string(output)))
			}
			return nil
		},
		Commands: func() (agenthook.Commands, error) {
			return agenthook.Commands{POSIX: codexEnable, PowerShell: codexEnable}, nil
		},
	}
}

func init() {
	agent := &cobra.Command{Use: "agent", Short: "Set up agent integrations", Long: "Connect agents to the selected Docbank vault with agent setup.", GroupID: groupInterfaces}
	agent.AddCommand(newAgentSetupCommand())
	rootCmd.AddCommand(agent)
}
