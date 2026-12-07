package main

import (
	"context"

	"github.com/spf13/cobra"
	"go.uber.org/fx"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/kit/lifecycle"
)

// oneShot runs a one-shot command body against the CLI graph. fn asks for a
// type the graph provides, or for a struct embedding fx.In that lists several.
// fx builds only what fn asks for, in field and parameter order, so a command
// that asks for no connection never dials, and therefore never starts, a
// daemon. Whatever the graph acquired is released when fn returns.
//
// A check that must fail before anything connects runs before the returned
// function is called, or in a provider the connection's consumer lists first.
//
// The graph dials with the command's context. A command that must dial under
// a context of its own, one that a signal or a deadline ends, dials by hand:
// waiting for the daemon launch lock ends only when the dial's context does.
func oneShot[P any](fn func(context.Context, P) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		return lifecycle.OneShot(cmd.Context(), fn, cliGraph(cmd, args))
	}
}

// cliGraph is the graph one invocation of cmd runs against.
func cliGraph(cmd *cobra.Command, args []string) fx.Option {
	return fx.Options(fx.Supply(cmd, cliCall{cmd: cmd, args: args}), cliProviders)
}

// cliCall is the parsed invocation.
type cliCall struct {
	cmd  *cobra.Command
	args []string
}

// vaultCall is an invocation bound to the vault's home directory. Resolving
// the directory contacts no daemon.
type vaultCall struct {
	cliCall

	layout home.Layout
}

// daemonCall is an invocation connected to the vault's daemon. Connecting
// starts a daemon when none is running.
type daemonCall struct {
	cliCall
	*daemonconn.Connection
}

// webConnection is a connection to a daemon that serves the compiled web
// application. Connecting replaces a daemon that does not.
type webConnection struct{ *daemonconn.Connection }

// nodeCall is a daemon call bound to the live node the first argument names.
type nodeCall struct {
	daemonCall

	node api.Node
}

// nodeIncludingTrashCall is a daemon call bound to the node the first
// argument names, whether or not the node is in the trash.
type nodeIncludingTrashCall struct {
	daemonCall

	node api.Node
}

// dialDaemon connects to the vault's daemon, starting one when none is
// running. Tests replace it to observe which commands connect.
var dialDaemon = daemonconn.Ensure

var cliProviders = fx.Provide(
	func(c cliCall) (vaultCall, error) {
		layout, err := home.Resolve()
		return vaultCall{cliCall: c, layout: layout}, err
	},
	func(lc fx.Lifecycle, cmd *cobra.Command) (*daemonconn.Connection, error) {
		return holdConnection(lc, cmd, dialDaemon)
	},
	func(lc fx.Lifecycle, cmd *cobra.Command) (webConnection, error) {
		c, err := holdConnection(lc, cmd, daemonconn.EnsureWeb)
		return webConnection{c}, err
	},
	func(c cliCall, connection *daemonconn.Connection) daemonCall {
		return daemonCall{cliCall: c, Connection: connection}
	},
	// The first argument is the node selector. Parsing needs no daemon, so a
	// malformed selector fails before anything connects.
	func(c cliCall) (nodeSelector, error) { return parseNodeSelector(c.args[0]) },
	func(selector nodeSelector, d daemonCall) (nodeCall, error) {
		node, err := selector.resolve(d.cmd.Context(), d.Connection)
		return nodeCall{daemonCall: d, node: node}, err
	},
	func(selector nodeSelector, d daemonCall) (nodeIncludingTrashCall, error) {
		node, err := selector.resolveIncludingTrash(d.cmd.Context(), d.Connection)
		return nodeIncludingTrashCall{daemonCall: d, node: node}, err
	},
)

// holdConnection dials for the invocation and releases the connection when
// the command body returns. fx constructors receive no context, so the dial
// uses the command's.
func holdConnection(
	lc fx.Lifecycle, cmd *cobra.Command, dial func(context.Context) (*daemonconn.Connection, error),
) (*daemonconn.Connection, error) {
	connection, err := dial(cmd.Context())
	if err != nil {
		return nil, err
	}
	lc.Append(fx.StopHook(connection.Close))
	return connection, nil
}
