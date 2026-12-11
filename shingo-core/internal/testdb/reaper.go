package testdb

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/testcontainers/testcontainers-go"
)

// The reaper removes the containers this package created whose creators are
// provably gone, before a process creates its own (startContainer): a backstop
// to testcontainers' Ryuk, which reaps a session's containers when its socket
// closes and cannot act for a session whose Ryuk never started. An orphan is
// known by the deadline its creator stamped on it, never by image or age: a
// live container cannot outlive its creator's -test.timeout, which `go test`
// enforces by panicking the binary, so a container past its deadline has no
// live creator. What keeps a container another process is using safe:
//
//   - only containers labelled labelOwner=owner are listed
//     (PIN: TestReapOrphans_IgnoresContainersItDoesNotOwn);
//   - one with no deadline label is kept
//     (PIN: TestReapOrphans_RemovesExpiredAndSparesLive), and so is one whose
//     label does not parse;
//   - the reap runs inside containerOnce before this process creates its
//     container, so it cannot reap its own.
const (
	// labelOwner marks a container as created by this package. It is the
	// entire candidate set: nothing without it is ever listed.
	labelOwner = "shingo.testdb"

	// ownerHarness is labelOwner's value on every container the harness
	// creates, and the set reapOrphansBestEffort collects: one value for every
	// process, since the reap clears containers other processes abandoned.
	// reapOrphans takes the owner as a parameter so this package's tests plant
	// fixtures under a value of their own (probeOwner), out of reach of a
	// sibling package's reap. PIN: TestReapOrphans_RemovesExpiredAndSparesLive
	ownerHarness = "1"

	// labelDeadline carries RFC3339Nano wall time after which the creating
	// test binary is provably gone. Absent or unparseable means "unknown",
	// which is treated as live.
	labelDeadline = "shingo.testdb.deadline"

	// reapSlack is added to the creating binary's -test.timeout. It covers
	// the gap between go test's timeout panic and the process actually
	// exiting (stack dump, SIGQUIT escalation, container teardown), so the
	// deadline should not pass while the creator is still winding down.
	reapSlack = 5 * time.Minute

	// reapTimeout bounds the whole reap. Reaping is best effort and must
	// never be the reason a suite hangs; a slow or wedged Docker daemon
	// costs this much and no more, and then tests proceed.
	reapTimeout = 30 * time.Second
)

// containerLabels returns the labels stamped on every container this package
// creates. A zero deadline (see containerDeadline) omits the deadline label
// entirely rather than writing something a reader would have to special-case:
// no label is already the "cannot tell, keep it" case.
func containerLabels(now time.Time) map[string]string {
	labels := map[string]string{labelOwner: ownerHarness}
	if d := containerDeadline(now); !d.IsZero() {
		labels[labelDeadline] = d.Format(time.RFC3339Nano)
	}
	return labels
}

// containerDeadline computes when this process's container becomes provably
// abandoned: the test binary's own -test.timeout, plus reapSlack.
//
// Returns the zero time when there is no timeout to derive it from — either
// the flag is absent (this package linked into something that is not a test
// binary) or it is explicitly 0, meaning `go test -timeout=0`, an unbounded
// run. Nothing can prove such a container's creator is gone, so it is stamped
// with no deadline and no other process will ever reap it. That is the correct
// answer rather than a gap: the alternative is picking a number on its behalf,
// which is exactly the guess this design exists to avoid.
func containerDeadline(now time.Time) time.Time {
	f := flag.Lookup("test.timeout")
	if f == nil {
		return time.Time{}
	}
	g, ok := f.Value.(flag.Getter)
	if !ok {
		return time.Time{}
	}
	d, ok := g.Get().(time.Duration)
	if !ok || d <= 0 {
		return time.Time{}
	}
	return now.Add(d + reapSlack)
}

// reapOrphans removes every container labelled labelOwner=owner whose declared
// deadline has passed, exited ones included (each holds its anonymous data
// volume until removed), and returns the IDs it removed. Errors are joined, not
// returned on the first, so one undeletable container does not shield the
// rest. Production passes ownerHarness; the reaper's own tests pass a value of
// their own (probeOwner), so their fixtures are invisible to a sibling's reap.
func reapOrphans(ctx context.Context, now time.Time, owner string) ([]string, error) {
	cli, err := testcontainers.NewDockerClientWithOpts(ctx)
	if err != nil {
		return nil, fmt.Errorf("reap: docker client: %w", err)
	}
	defer cli.Close()

	found, err := cli.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(filters.Arg("label", labelOwner+"="+owner)),
	})
	if err != nil {
		return nil, fmt.Errorf("reap: list containers: %w", err)
	}

	var removed []string
	var errs []error
	for _, c := range found {
		raw, ok := c.Labels[labelDeadline]
		if !ok {
			continue // no declared deadline: cannot tell, so keep.
		}
		deadline, parseErr := time.Parse(time.RFC3339Nano, raw)
		if parseErr != nil {
			errs = append(errs, fmt.Errorf("reap: container %s has unparseable %s=%q: %w", c.ID[:12], labelDeadline, raw, parseErr))
			continue // unparseable is also cannot-tell, so keep.
		}
		if !now.After(deadline) {
			continue // its creator may still be running.
		}
		if rmErr := cli.ContainerRemove(ctx, c.ID, container.RemoveOptions{
			Force:         true,
			RemoveVolumes: true,
		}); rmErr != nil {
			errs = append(errs, fmt.Errorf("reap: remove %s: %w", c.ID[:12], rmErr))
			continue
		}
		removed = append(removed, c.ID)
	}
	return removed, errors.Join(errs...)
}

// reapOrphansBestEffort is the production entry point: it reports to stderr and
// never fails the run. A reap that cannot happen is a tidiness problem; a reap
// that stops the suite would be a worse one than the debris it is clearing.
// Writes go straight to os.Stderr rather than through the standard logger,
// which test code elsewhere in this repo has been observed to redirect.
func reapOrphansBestEffort() {
	// It recovers: testcontainers' docker-host resolution panics rather than
	// erroring when it cannot resolve a socket path (Linux with no
	// $XDG_RUNTIME_DIR), and a panic here would fail every test in the binary
	// before its container is tried. A failed reap costs disk, not correctness.
	// Scar: testdb-reap-panic-failed-suite
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "testdb: orphan reap skipped (docker host unresolvable: %v)\n", r)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), reapTimeout)
	defer cancel()

	removed, err := reapOrphans(ctx, time.Now(), ownerHarness)
	if len(removed) > 0 {
		fmt.Fprintf(os.Stderr, "testdb: reaped %d orphaned container(s) past their declared deadline\n", len(removed))
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "testdb: orphan reap incomplete: %v\n", err)
	}
}
