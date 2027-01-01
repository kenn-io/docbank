package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
)

const nodeIDSelectorPrefix = "id:"

const nodeSelectorHint = `a node is "/abs/path" or "id:N"; run "docbank document tree /" to see paths and ids`
const missingNodeIDHint = `ids come from "docbank document tree" or "docbank search <name>"; trashed nodes: "docbank trash list"`

type nodeSelector struct {
	raw  string
	path string
	id   int64
}

func parseNodeSelector(raw string) (nodeSelector, error) {
	selector := nodeSelector{raw: raw}
	if after, ok := strings.CutPrefix(raw, nodeIDSelectorPrefix); ok {
		digits := after
		id, err := strconv.ParseInt(digits, 10, 64)
		if err != nil || id < 1 || strconv.FormatInt(id, 10) != digits {
			return nodeSelector{}, withHint(usageError(fmt.Errorf(
				"invalid node selector %q: use id:<positive-decimal>", raw)), nodeSelectorHint)
		}
		selector.id = id
		return selector, nil
	}
	if !strings.HasPrefix(raw, "/") {
		return nodeSelector{}, withHint(usageError(errors.New(
			"node selector must be an absolute virtual path or id:<positive-decimal>")), nodeSelectorHint)
	}
	selector.path = raw
	return selector, nil
}

func (s nodeSelector) resolve(ctx context.Context, c *daemonconn.Connection) (api.Node, error) {
	n, err := s.resolveIncludingTrash(ctx, c)
	if err != nil {
		return api.Node{}, err
	}
	if n.TrashedAt != "" {
		return api.Node{}, withHint(
			fmt.Errorf("resolving %q: node is trashed: %w", s.raw, corestore.ErrNotFound),
			`list restorable nodes with "docbank trash list"`)
	}
	return n, nil
}

func (s nodeSelector) resolveIncludingTrash(
	ctx context.Context, c *daemonconn.Connection,
) (api.Node, error) {
	var (
		n   *api.Node
		err error
	)
	if s.id != 0 {
		n, err = c.API().GetNode(ctx, &apiclient.GetNodeRequestOptions{PathParams: &apiclient.GetNodePath{ID: s.id}})
	} else {
		n, err = c.API().ResolvePath(ctx, &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: s.path}})
	}
	if err != nil {
		err = fmt.Errorf("resolving %q: %w", s.raw, err)
		if errors.Is(err, corestore.ErrNotFound) {
			hint := `list paths with "docbank document tree" or find by name with "docbank search <name>"`
			if s.isID() {
				hint = missingNodeIDHint
			}
			if c.Hosted() {
				hint = `list paths with "docbank document tree" and the same --provider and --vault`
			}
			err = withHint(err, hint)
		}
		return api.Node{}, err
	}
	return *n, nil
}

func (s nodeSelector) isID() bool { return s.id != 0 }

func formatNodeSelector(id int64) string {
	return nodeIDSelectorPrefix + strconv.FormatInt(id, 10)
}

func parseRestoreNodeID(raw string) (int64, error) {
	if strings.HasPrefix(raw, nodeIDSelectorPrefix) {
		selector, err := parseNodeSelector(raw)
		if err != nil {
			return 0, err
		}
		return selector.id, nil
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 1 {
		return 0, usageError(fmt.Errorf(
			"invalid node id %q: use a positive decimal or id:<positive-decimal>", raw))
	}
	return id, nil
}
