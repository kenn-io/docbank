package packagetest

import (
	"bytes"
	"cmp"
	"errors"
	"flag"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
)

const (
	shardTestParentEnv = "DOCBANK_SHARD_TEST_PARENT"
	shardTestRecordEnv = "DOCBANK_SHARD_TEST_RECORD"
	shardTestFailEnv   = "DOCBANK_SHARD_TEST_FAIL"
	shardTestExitEnv   = "DOCBANK_SHARD_TEST_EXIT"
	shardTestMeetEnv   = "DOCBANK_SHARD_TEST_MEET"
	shardTestBlockEnv  = "DOCBANK_SHARD_TEST_BLOCK"
	// shardTestLookupEnv prefixes a variable each test looks up under its own
	// name, so the test log shows which tests' entries it kept.
	shardTestLookupEnv = "DOCBANK_SHARD_TEST_LOOKUP_"
)

// recordShardRun records which process ran the calling test, and the
// -test.parallel value it ran with, when a TestRunShards parent started this
// binary. TestShardChildA and
// TestShardChildB wait for each other, so they finish only when two children
// run at once.
func recordShardRun(t *testing.T) {
	t.Helper()
	if os.Getenv(shardTestParentEnv) != "1" {
		return
	}
	// A helper process the test starts from this binary must run as a test
	// binary, not wait for tests to serve.
	require.Empty(t, os.Getenv(shardMarkerEnv))
	name := strings.ReplaceAll(t.Name(), "/", ".")
	_ = os.Getenv(shardTestLookupEnv + name)
	if os.Getenv(shardTestBlockEnv) == t.Name() {
		<-t.Context().Done()
	}
	parallel := flag.Lookup("test.parallel").Value.String()
	record := filepath.Join(os.Getenv(shardTestRecordEnv), name+"-"+strconv.Itoa(os.Getpid()))
	require.NoError(t, os.WriteFile(record, []byte(parallel), 0o600))
	if t.Name() == "TestShardChildA" || t.Name() == "TestShardChildB" {
		connection, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", os.Getenv(shardTestMeetEnv))
		require.NoError(t, err)
		_, err = connection.Read(make([]byte, 1))
		require.NoError(t, errors.Join(err, connection.Close()))
	}
	if os.Getenv(shardTestExitEnv) == t.Name() {
		os.Exit(3)
	}
	if os.Getenv(shardTestFailEnv) == t.Name() {
		t.Fatal("synthetic test failure")
	}
}

func TestShardChildA(t *testing.T) { recordShardRun(t) }
func TestShardChildB(t *testing.T) { recordShardRun(t) }
func TestShardChildC(t *testing.T) { recordShardRun(t) }

// TestShardChildBlock is not one of TestRunShards' tests; TestRunShardsTimeout
// blocks it.
func TestShardChildBlock(t *testing.T) { recordShardRun(t) }

// BenchmarkShardChildA matches the tests' -test.run pattern, which runs
// tests but never benchmarks.
func BenchmarkShardChildA(b *testing.B) {
	for b.Loop() {
	}
}

// TestShardChildSplit's nested names check that each element of a split
// subtest matches exactly: group/inner must not also run group/outer_inner.
func TestShardChildSplit(t *testing.T) {
	for _, name := range []string{"one", "two", "group/inner", "group/outer_inner"} {
		t.Run(name, recordShardRun)
	}
}

// meetShardTests answers the first two connections together, once both
// have arrived.
func meetShardTests(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		var connections []net.Conn
		for len(connections) < 2 {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			connections = append(connections, connection)
		}
		for _, connection := range connections {
			_, _ = connection.Write([]byte{1})
			_ = connection.Close()
		}
	}()
	return listener.Addr().String()
}

// shardParentCommand runs this binary as a RunShards parent with shard slots
// of its own, so children of other packages or of a concurrent run of this
// test cannot hold the slots its children need.
func shardParentCommand(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)
	command := exec.CommandContext(t.Context(), executable, args...)
	tmp := t.TempDir()
	// os.TempDir reads TMPDIR on Unix and TMP or TEMP on Windows.
	command.Env = append(os.Environ(), shardTestParentEnv+"=1", "TMPDIR="+tmp, "TMP="+tmp, "TEMP="+tmp)
	return command
}

func TestRunShards(t *testing.T) {
	if runtime.NumCPU() < 2 {
		t.Skip("the child rendezvous requires two shard slots")
	}
	wd, err := os.Getwd()
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		fail     string
		exit     string
		output   string
		children int
		// parallel is the run's -test.parallel value, 2 when unset.
		parallel int
	}{
		{name: "success", children: 2},
		// The run starts as many children as the machine's CPUs allow, up to
		// one for each test, so their number varies.
		{name: "divided parallel", parallel: 10},
		{name: "failure", fail: "TestShardChildB", output: "--- FAIL: TestShardChildB", children: 2},
		// The split subtest runs first, so the child that exits during it
		// later runs TestShardChildA or TestShardChildB in a new child. The
		// exited child's run leaves nothing in the test log.
		{name: "exit", exit: "TestShardChildSplit/one",
			output: "test shard exited while running ^TestShardChildSplit$/^one$", children: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parallel := cmp.Or(tc.parallel, 2)
			records := t.TempDir()
			testLog := filepath.Join(t.TempDir(), "testlog")
			args := []string{"-test.run=^(?:Test|Benchmark)ShardChild(?:[ABC]|Split)$",
				"-test.parallel=" + strconv.Itoa(parallel), "-test.v=true", "-test.testlogfile=" + testLog}
			if deadline, ok := t.Deadline(); ok {
				// When TestShardChildA and TestShardChildB do not run at once,
				// the one waiting for the other times out in its child, which
				// names it, well before this test's own deadline.
				args = append(args, "-test.timeout="+(time.Until(deadline)/2).String())
			}
			command := shardParentCommand(t, args...)
			command.Env = append(command.Env, shardTestRecordEnv+"="+records,
				shardTestFailEnv+"="+tc.fail, shardTestExitEnv+"="+tc.exit, shardTestMeetEnv+"="+meetShardTests(t))
			output, err := command.CombinedOutput()
			if tc.output != "" {
				exitErr, ok := errors.AsType[*exec.ExitError](err)
				require.True(t, ok, "%v\n%s", err, output)
				require.Equal(t, 1, exitErr.ExitCode())
				require.Contains(t, string(output), tc.output)
			} else {
				require.NoError(t, err, string(output))
			}
			require.NotContains(t, string(output), "no tests to run")

			// Every selected test and split subtest ran once, outside the
			// parent, and a failure did not stop the others.
			entries, err := os.ReadDir(records)
			require.NoError(t, err)
			runs := map[string]string{}
			childParallel := map[string]int{}
			for _, entry := range entries {
				name, pid, found := strings.Cut(entry.Name(), "-")
				require.True(t, found, entry.Name())
				require.NotContains(t, runs, name, "test ran twice")
				runs[name] = pid
				value, err := os.ReadFile(filepath.Join(records, entry.Name()))
				require.NoError(t, err)
				childParallel[pid], err = strconv.Atoi(string(value))
				require.NoError(t, err)
			}
			require.ElementsMatch(t, []string{"TestShardChildA", "TestShardChildB", "TestShardChildC",
				"TestShardChildSplit.one", "TestShardChildSplit.two", "TestShardChildSplit.group.inner",
				"TestShardChildSplit.group.outer_inner"}, slices.Collect(maps.Keys(runs)))
			require.NotEqual(t, runs["TestShardChildA"], runs["TestShardChildB"])
			pids := slices.Compact(slices.Sorted(maps.Values(runs)))
			if tc.children != 0 {
				require.Len(t, pids, tc.children)
			}
			// Together the children run no more tests at once than -parallel
			// allows one process. TestShardChildA and TestShardChildB need two
			// children at once, so each may run at most half.
			for _, value := range childParallel {
				require.Positive(t, value)
				require.LessOrEqual(t, value, parallel/2, childParallel)
			}
			// A child that exits early is replaced by one that runs after it,
			// so only runs whose children all run at once divide -parallel.
			if tc.exit == "" {
				total := 0
				for _, value := range childParallel {
					total += value
				}
				require.LessOrEqual(t, total, parallel, childParallel)
			}
			require.NotContains(t, pids, strconv.Itoa(command.Process.Pid))

			// go test keys its cache on one log: a single header, then each
			// test run's entries from the directory the children started in,
			// including runs after a child's first.
			data, err := os.ReadFile(testLog)
			require.NoError(t, err)
			require.True(t, bytes.HasPrefix(data, []byte("# test log\n")), string(data))
			require.Equal(t, 1, bytes.Count(data, []byte("# test log")), string(data))
			require.Equal(t, 7, bytes.Count(data, []byte("chdir "+wd+"\n")), string(data))
			// Each test that finished left its entries once; the child that
			// exited took the entries of its unfinished run with it.
			for _, name := range []string{"TestShardChildA", "TestShardChildB", "TestShardChildC",
				"TestShardChildSplit.one", "TestShardChildSplit.two", "TestShardChildSplit.group.inner",
				"TestShardChildSplit.group.outer_inner"} {
				want := 1
				if strings.ReplaceAll(tc.exit, "/", ".") == name {
					want = 0
				}
				require.Equal(t, want, bytes.Count(data, []byte("getenv "+shardTestLookupEnv+name+"\n")), "%s\n%s", name, data)
			}
			require.NotContains(t, string(data), shardLogFlushEnv)
			require.True(t, bytes.HasSuffix(data, []byte("\n")), string(data))
		})
	}
}

// TestRunShardsCPUList checks that -test.cpu runs each test once for each
// listed CPU count. -test.parallel=1 would put every test in one child.
func TestRunShardsCPUList(t *testing.T) {
	command := shardParentCommand(t, "-test.run=^TestShardChild(?:C|Split)$", "-test.cpu=1,2",
		"-test.parallel=1", "-test.v=true")
	command.Env = append(command.Env, shardTestRecordEnv+"="+t.TempDir())
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	require.Equal(t, 2, strings.Count(string(output), "--- PASS: TestShardChildC ("), string(output))
	require.Equal(t, 2, strings.Count(string(output), "--- PASS: TestShardChildSplit ("), string(output))
}

// TestRunShardsShuffle checks that -test.shuffle reorders the tests, prints
// the seed once and repeats the order for that seed. -test.parallel=1 puts
// every test in one child, so the output shows the order.
func TestRunShardsShuffle(t *testing.T) {
	order := func(shuffle string) []string {
		command := shardParentCommand(t, "-test.run=^TestShardChild(?:Block|C|Split)$", "-test.shuffle="+shuffle,
			"-test.parallel=1", "-test.v=true")
		command.Env = append(command.Env, shardTestRecordEnv+"="+t.TempDir())
		output, err := command.CombinedOutput()
		require.NoError(t, err, string(output))
		if shuffle != "off" {
			require.Equal(t, 1, strings.Count(string(output), "-test.shuffle "), string(output))
			require.Contains(t, string(output), "-test.shuffle "+shuffle+"\n")
		}
		var runs []string
		for line := range strings.Lines(string(output)) {
			// A split subtest's run also starts its parent, which is not a
			// queued test of its own.
			name, found := strings.CutPrefix(strings.TrimSpace(line), "=== RUN   ")
			if found && name != "TestShardChildSplit" {
				runs = append(runs, name)
			}
		}
		return runs
	}

	listed := order("off")
	shuffled := order("1")
	require.ElementsMatch(t, listed, shuffled)
	require.NotEqual(t, listed, shuffled)
	require.Equal(t, shuffled, order("1"))
	// Ordinary tests mix with split ones rather than all running first or last.
	var kinds strings.Builder
	for _, name := range shuffled {
		if strings.HasPrefix(name, "TestShardChildSplit/") {
			kinds.WriteString("S")
		} else {
			kinds.WriteString("O")
		}
	}
	require.Regexp(t, "S.*O.*S", kinds.String(), shuffled)
}

// TestRunShardsTimeout checks that a test still running at the package's
// -test.timeout fails in its child, and that the output names it.
func TestRunShardsTimeout(t *testing.T) {
	// The deadline passes before the children start, so each times out at
	// once. A child that ignored the deadline would block forever.
	command := shardParentCommand(t, "-test.run=^TestShardChild(?:Block|C)$", "-test.parallel=1", "-test.timeout=1ns")
	command.Env = append(command.Env, shardTestRecordEnv+"="+t.TempDir(), shardTestBlockEnv+"=TestShardChildBlock")
	output, err := command.CombinedOutput()
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	require.True(t, ok, "%v\n%s", err, output)
	require.Equal(t, 1, exitErr.ExitCode(), string(output))
	require.Contains(t, string(output), "panic: test timed out")
	require.Contains(t, string(output), "test shard exited while running ^TestShardChildBlock$")
}

func TestAcquireSlotDeadline(t *testing.T) {
	dir := t.TempDir()
	for i := range 2 {
		holder := flock.New(filepath.Join(dir, strconv.Itoa(i)))
		require.NoError(t, holder.Lock())
		t.Cleanup(func() { _ = holder.Unlock() })
	}
	// Every slot is busy and the deadline has passed, so the wait must end
	// at once with an error that names the timeout.
	_, err := newShardSlots(dir, 2).acquire(t.Context(), 0, time.Now())
	require.ErrorContains(t, err, "the package's -test.timeout passed")
}

func TestAcquireSlotClaimsOtherFreeSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		holder0 := flock.New(filepath.Join(dir, "0"))
		holder1 := flock.New(filepath.Join(dir, "1"))
		require.NoError(t, holder0.Lock())
		t.Cleanup(func() { _ = holder0.Unlock() })
		require.NoError(t, holder1.Lock())
		t.Cleanup(func() { _ = holder1.Unlock() })

		type result struct {
			slot *flock.Flock
			err  error
		}
		done := make(chan result, 1)
		go func() {
			slot, err := newShardSlots(dir, 2).acquire(t.Context(), 0, time.Time{})
			done <- result{slot: slot, err: err}
		}()
		synctest.Wait()

		// Release slot 1 while slot 0 (the waiter's own index) stays locked.
		require.NoError(t, holder1.Unlock())

		got := <-done
		require.NoError(t, got.err)
		t.Cleanup(func() { _ = got.slot.Unlock() })
		require.Equal(t, holder1.Path(), got.slot.Path())
	})
}

func TestAcquireSlotDoesNotStarveWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		busy := newShardSlots(dir, 1)
		first := newShardSlots(dir, 1)
		second := newShardSlots(dir, 1)

		slot, err := busy.acquire(t.Context(), 0, time.Time{})
		require.NoError(t, err)

		type acquireResult struct {
			name string
			slot *flock.Flock
			err  error
		}
		acquired := make(chan acquireResult, 3)
		startWaiter := func(name string, s shardSlots) {
			go func() {
				got, err := s.acquire(t.Context(), 0, time.Time{})
				acquired <- acquireResult{name: name, slot: got, err: err}
			}()
		}

		// Queue two waiters while busy holds the only slot.
		startWaiter("first", first)
		synctest.Wait()
		startWaiter("second", second)
		synctest.Wait()

		// Advance partway through the poll interval, then release and
		// immediately re-request the slot like a busy package cycling tests.
		time.Sleep(slotPollInterval / 2)
		require.NoError(t, slot.Unlock())
		startWaiter("busy", busy)

		var gotOrder []string
		for range 3 {
			res := <-acquired
			require.NoError(t, res.err)
			gotOrder = append(gotOrder, res.name)
			require.NoError(t, res.slot.Unlock())
		}
		require.Equal(t, []string{"first", "second", "busy"}, gotOrder)
	})
}
