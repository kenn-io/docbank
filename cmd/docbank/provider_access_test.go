package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/docbank/provider"
	"go.kenn.io/docbank/docbank/provider/exampleservice"
	"go.kenn.io/docbank/internal/config"
)

const (
	providerExampleHelperArg = "docbank-provider-example-helper"
	providerFaultyHelperArg  = "docbank-provider-faulty-helper"
)

// Faults runFaultyExampleHelper can add to the example helper.
const (
	// faultDropsOpen opens the vault, then fails before answering.
	faultDropsOpen = "drops-open"
	// faultAnswersOpenTwice opens the vault, then answers as if asked again.
	faultAnswersOpenTwice = "answers-open-twice"
	// faultStallsWaiting never answers once an open is waiting for the
	// person. It leaves a file beside the state file when it stalls.
	faultStallsWaiting = "stalls-waiting"
)

// runFaultyExampleHelper is the example helper with one fault, for the cases
// where Docbank gets no answer to an open. args are the example helper's own,
// starting with --state and the state file.
func runFaultyExampleHelper(fault string, args []string) int {
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		return 1
	}
	request, err := provider.DecodeRequest(bytes.NewReader(data))
	if err != nil {
		return 2
	}
	if fault == faultStallsWaiting && request.Operation == provider.OperationOpen {
		state, err := exampleservice.Load(args[1])
		if err != nil {
			return 1
		}
		if _, waiting := state.Pending[request.RequestID]; waiting {
			if os.WriteFile(args[1]+".stalled", nil, 0o600) != nil {
				return 1
			}
			interrupted := make(chan os.Signal, 1)
			signal.Notify(interrupted, os.Interrupt)
			<-interrupted
		}
	}
	var out bytes.Buffer
	code := exampleservice.Run(args, bytes.NewReader(data), &out, os.Stderr)
	var response provider.Response
	if code == 0 && json.Unmarshal(out.Bytes(), &response) != nil {
		return 1
	}
	if fault == faultDropsOpen && request.Operation == provider.OperationOpen && response.Status == provider.StatusReady {
		return 1
	}
	if fault == faultAnswersOpenTwice && request.Operation == provider.OperationOpen && response.Status == provider.StatusReady {
		out.Reset()
		code = exampleservice.Run(args, bytes.NewReader(data), &out, os.Stderr)
	}
	_, _ = os.Stdout.Write(out.Bytes())
	return code
}

// exampleProvider configures a connection named work to the example hosting
// service and returns the service's state file. A fault makes the helper
// misbehave as runFaultyExampleHelper describes.
func exampleProvider(t *testing.T, fault ...string) string {
	t.Helper()
	t.Setenv(config.ProviderConfigHomeEnv, t.TempDir())
	state := filepath.Join(t.TempDir(), "service.json")
	exampleService(t, state, "init", "--vault", "Studio documents")
	executable, err := os.Executable()
	require.NoError(t, err)
	helperMode := []string{providerExampleHelperArg}
	if len(fault) > 0 {
		helperMode = []string{providerFaultyHelperArg, fault[0]}
	}
	document, err := json.Marshal(map[string]any{
		"version": 1, "name": "work",
		"origin": "https://vaults.example.test", "mount_prefix": "/documents",
		"browser_origin": "https://app.example.test",
		"helper":         append(append([]string{executable}, helperMode...), "--state", state, "--browser-origin", "https://app.example.test"),
	})
	require.NoError(t, err)
	out, err := configureProvider(t, string(document))
	require.NoError(t, err, out)
	return state
}

// exampleService runs one of the example service's own commands, as the
// person deciding in a browser would.
func exampleService(t *testing.T, state, command string, flags ...string) string {
	t.Helper()
	var out, errs bytes.Buffer
	args := append(append([]string{"--state", state}, flags...), command)
	require.Equal(t, 0, exampleservice.Run(args, nil, &out, &errs), errs.String())
	return out.String()
}

func exampleServiceState(t *testing.T, path string) exampleservice.State {
	t.Helper()
	state, err := exampleservice.Load(path)
	require.NoError(t, err)
	return state
}

// decideWhenAsked answers the waiting open with decision the first time the
// command pauses for the person, in place of the pause.
func decideWhenAsked(t *testing.T, state, decision string) {
	t.Helper()
	pause := providerAccessPause
	t.Cleanup(func() { providerAccessPause = pause })
	providerAccessPause = func(context.Context) error {
		providerAccessPause = pause
		exampleService(t, state, decision)
		return nil
	}
}

func TestProviderAccessNeedsApprovalThenOpensRenewsAndReleases(t *testing.T) {
	state := exampleProvider(t)

	out, err := runCLI(t, "provider", "access", "work", "Studio documents", "--wait", "0")
	require.ErrorContains(t, err, "waiting for your approval at https://app.example.test/approve/", out)
	require.Empty(t, exampleServiceState(t, state).Opens)

	require.Equal(t, "Approved 1 waiting open(s)\n", exampleService(t, state, "approve"))
	out, err = runCLI(t, "provider", "access", "work", "Studio documents", "--wait", "0", "--json")
	require.NoError(t, err, out)
	require.NotContains(t, out, "example_", "the credential is never printed")
	var access providerAccess
	require.NoError(t, json.Unmarshal([]byte(out), &access))
	require.Equal(t, "Studio documents", access.Vault.Name)
	require.Equal(t, []provider.Action{provider.ActionRead}, access.Actions)
	require.Equal(t, "https://vaults.example.test/documents/"+access.Vault.ID.String(), access.Mount)

	opens := exampleServiceState(t, state).Opens
	require.Len(t, opens, 1)
	for _, open := range opens {
		require.Equal(t, int64(2), open.Generation, "the check renews the first credential")
		require.True(t, open.Released, "the check ends its open")
	}

	// Asking for more than the approval covers needs the person again.
	out, err = runCLI(t, "provider", "access", "work", access.Vault.ID.String(), "--actions", "upload,read", "--wait", "0")
	require.ErrorContains(t, err, "waiting for your approval", out)
	exampleService(t, state, "decline")
	out, err = runCLI(t, "provider", "access", "work", "No such vault", "--wait", "0")
	require.EqualError(t, err, `provider work has no vault "No such vault"; vaults: "Studio documents" (ID `+access.Vault.ID.String()+`)`, out)
}

func TestChooseProviderVaultPrefersAnIDOverAName(t *testing.T) {
	studio := provider.Vault{ID: uuid.New(), Name: "Studio"}
	lookalike := provider.Vault{ID: uuid.New(), Name: studio.ID.String()}

	chosen, err := chooseProviderVault([]provider.Vault{lookalike, studio}, "work", studio.ID.String())
	require.NoError(t, err)
	require.Equal(t, studio, chosen)
}

func TestProviderAccessWaitsWhileThePersonDecides(t *testing.T) {
	state := exampleProvider(t)
	decideWhenAsked(t, state, "approve")
	out, err := runCLI(t, "provider", "access", "work", "Studio documents", "--actions", "read,upload", "--wait", "1m")
	require.NoError(t, err, out)
	page, rest, found := strings.Cut(out, "\nProvider work lets this computer read and upload to Studio documents\n")
	require.True(t, found, out)
	require.Regexp(t, `^Approve this request in your browser:\n  https://app\.example\.test/approve/[0-9a-f-]+$`, page)
	require.Contains(t, rest, "Address: https://vaults.example.test/documents/")
	require.Empty(t, exampleServiceState(t, state).Pending)
}

func TestProviderAccessReportsADeclinedRequest(t *testing.T) {
	state := exampleProvider(t)
	decideWhenAsked(t, state, "decline")
	out, err := runCLI(t, "provider", "access", "work", "Studio documents", "--wait", "1m")
	require.ErrorContains(t, err, "provider work denied the open (approval_declined)", out)
	require.Empty(t, exampleServiceState(t, state).Opens)
}

func TestProviderAccessEndsAnOpenWhoseAnswerWasLost(t *testing.T) {
	state := exampleProvider(t, faultDropsOpen)
	_, err := runCLI(t, "provider", "access", "work", "Studio documents", "--wait", "0")
	require.ErrorContains(t, err, "waiting for your approval")
	exampleService(t, state, "approve")

	out, err := runCLI(t, "provider", "access", "work", "Studio documents", "--wait", "0")
	require.ErrorContains(t, err, "asking provider work to open the vault", out)
	opens := exampleServiceState(t, state).Opens
	require.Len(t, opens, 1, "the service opened the vault before its helper failed")
	for _, open := range opens {
		require.True(t, open.Released)
	}
}

func TestProviderAccessEndsAnOpenTheServiceSaysItAlreadyAnswered(t *testing.T) {
	state := exampleProvider(t, faultAnswersOpenTwice)
	_, err := runCLI(t, "provider", "access", "work", "Studio documents", "--wait", "0")
	require.ErrorContains(t, err, "waiting for your approval")
	exampleService(t, state, "approve")

	out, err := runCLI(t, "provider", "access", "work", "Studio documents", "--wait", "0")
	require.ErrorContains(t, err, "provider work already answered this open (already_issued)", out)
	opens := exampleServiceState(t, state).Opens
	require.Len(t, opens, 1)
	for _, open := range opens {
		require.True(t, open.Released)
	}
}

func TestProviderAccessStopsWaitingWhenTheHelperStalls(t *testing.T) {
	state := exampleProvider(t, faultStallsWaiting)
	poll := providerAccessPoll
	exchange := providerAccessExchange
	t.Cleanup(func() {
		providerAccessPoll = poll
		providerAccessExchange = exchange
	})
	providerAccessPoll = 10 * time.Millisecond

	var openCalls int
	var stalledHadDeadline bool
	var stalledErr error
	providerAccessExchange = func(ctx context.Context, helper []string, request provider.Request) (provider.Response, error) {
		resp, err := exchange(ctx, helper, request)
		if request.Operation == provider.OperationOpen {
			openCalls++
			if openCalls == 2 {
				_, stalledHadDeadline = ctx.Deadline()
				stalledErr = ctx.Err()
			}
		}
		return resp, err
	}

	out, err := runCLI(t, "provider", "access", "work", "Studio documents", "--wait", "5s")
	require.ErrorContains(t, err, "waiting for your approval at https://app.example.test/approve/", out)
	require.FileExists(t, state+".stalled", "the command asked again and the helper stalled")
	require.GreaterOrEqual(t, openCalls, 2, "the command attempted a second open call")
	require.True(t, stalledHadDeadline, "--wait bounds the second open call with a deadline")
	require.ErrorIs(t, stalledErr, context.DeadlineExceeded, "--wait ends the stalled call, not the helper timeout")
	require.Len(t, exampleServiceState(t, state).Pending, 1, "the person can still approve the request")
}
