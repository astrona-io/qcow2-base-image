package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/astrona-io/qcow2-base-image/internal/qemurun"
)

// testBootHostname is the local-hostname testBootMetaData hands the fork.
// A hostname in the meta-data makes cloud-init set it already in its local
// (pre-network) stage, which is exactly what an astrona lab VM does with its
// own hostname at first boot.
const testBootHostname = "test-boot"

var checkBootCmd = &cobra.Command{
	Use:   "check-boot",
	Short: "Boot a throwaway fork of the built artifact the way a lab VM boots it and fail on cloud-init warnings",
	Long: `Forks build/<tag>-<arch>.qcow2 into a disposable overlay (like test-boot),
boots it headless with a fresh instance-id and a meta-data hostname, and
checks first boot the way a consumer of the image sees it:

  - cloud-init finished with no errors and no recoverable errors (astrona
    prints every recoverable error as a warning in each lab run),
  - the hostname from the meta-data was applied,
  - systemd reported no ordering cycle (a broken unit drop-in in the image
    would make systemd drop jobs at boot).

The artifact itself is never written to; the fork is deleted on exit.`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		ctx := cmd.Context()

		r, _, err := resolveBuild(cmd)
		if err != nil {
			return err
		}

		artifactPath := filepath.Join(r.BuildDir, r.FinalImageName)
		if _, err := os.Stat(artifactPath); err != nil {
			return fmt.Errorf("%s not found, run 'astroimg build' first: %w", artifactPath, err)
		}

		fork, err := newTestFork(ctx, r.RuntimeDir, artifactPath, r.Arch, flagSSHPort, true, flagVerbose, r.SSHUser)
		if err != nil {
			return err
		}
		defer fork.cleanup()

		return fork.checkFirstBoot(ctx, flagCloudInitTimeout)
	},
}

// checkFirstBoot waits for cloud-init on the fork, then checks its result,
// the applied hostname and the boot journal for ordering cycles. Every
// check runs; the returned error lists each one that failed.
func (f *testFork) checkFirstBoot(ctx context.Context, timeout time.Duration) error {
	if err := f.waitCloudInitDone(ctx, timeout); err != nil {
		return err
	}

	var failures []string

	status, err := f.ssh(ctx, "sudo cloud-init status --long")
	fmt.Printf("cloud-init status --long:\n%s\n", status)

	// Exit 0 is a clean run; 1 is an error, 2 is "done" with recoverable
	// errors. Both of the latter surface as warnings or failures downstream.
	if err != nil {
		failures = append(failures, "cloud-init reported errors or recoverable errors (see status above)")

		if trace, terr := f.ssh(ctx, "sudo grep -n -A20 -E 'WARNING|ERROR|Traceback' /var/log/cloud-init.log | head -n 120"); terr == nil {
			fmt.Printf("cloud-init.log warnings/errors:\n%s\n", trace)
		}
	}

	hostname, err := f.ssh(ctx, "hostname")
	if err != nil {
		failures = append(failures, fmt.Sprintf("reading the hostname: %v", err))
	} else if got := strings.TrimSpace(hostname); got != testBootHostname {
		failures = append(failures, fmt.Sprintf("hostname is %q, want %q from the meta-data", got, testBootHostname))
	} else {
		fmt.Printf("hostname: %s (from the meta-data)\n", got)
	}

	cycles, err := f.ssh(ctx, "sudo journalctl -b --no-pager -o cat | grep -i 'ordering cycle' || true")
	if err != nil {
		failures = append(failures, fmt.Sprintf("reading the boot journal: %v", err))
	} else if strings.TrimSpace(cycles) != "" {
		failures = append(failures, "systemd reported an ordering cycle at boot:\n"+strings.TrimSpace(cycles))
	}

	if len(failures) > 0 {
		return fmt.Errorf("first-boot check failed:\n  - %s", strings.Join(failures, "\n  - "))
	}

	fmt.Println("first-boot check passed: cloud-init clean, hostname applied, no ordering cycle")

	return nil
}

// waitCloudInitDone polls `cloud-init status` on fresh SSH connections
// until it leaves the running state (see qemurun.WaitForCloudInit for why
// not one long `--wait` session).
func (f *testFork) waitCloudInitDone(ctx context.Context, timeout time.Duration) error {
	deadlineCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		out, _ := f.ssh(deadlineCtx, "sudo cloud-init status")
		status := out

		if strings.Contains(status, "status: done") || strings.Contains(status, "status: error") || strings.Contains(status, "status: disabled") {
			return nil
		}

		select {
		case <-deadlineCtx.Done():
			return fmt.Errorf("cloud-init never finished on the fork within %s (last status: %s)", timeout, strings.TrimSpace(status))
		case <-time.After(5 * time.Second):
		}
	}
}

// ssh runs a fixed remote command on the fork with a 2-minute bound.
func (f *testFork) ssh(ctx context.Context, remoteCmd string) (string, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	out, err := qemurun.RunSSH(attemptCtx, f.keyPath, f.knownHostsFile, f.sshPort, f.sshUser, "localhost", remoteCmd)

	return string(out), err
}
