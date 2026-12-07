//go:build unix

package browser

import (
	"errors"
	"os/exec"
	"syscall"
	"testing"
)

// TestStopProcessGroupIgnoresNoGroup checks that a pgid of zero or one names no group, so nothing is signalled. A
// signal to -1 would reach every process of the user.
func TestStopProcessGroupIgnoresNoGroup(t *testing.T) {
	t.Parallel()

	for _, pgid := range []int{0, 1, -1} {
		if err := stopProcessGroup(pgid); err != nil {
			t.Fatalf("stopProcessGroup(%d) error = %v, want nil", pgid, err)
		}
	}
}

// TestStopProcessGroupKillsEveryMember starts a leader in its own group and a second process in that group. Both are
// children of the test, so the test reaps them. stopProcessGroup must kill both and return once the group is empty.
func TestStopProcessGroupKillsEveryMember(t *testing.T) {
	leader := exec.Command("sleep", "60")
	isolateBrowserProcess(leader)
	if err := leader.Start(); err != nil {
		t.Fatalf("start group leader: %v", err)
	}
	pgid := leader.Process.Pid
	leaderDone := make(chan struct{})
	go func() {
		_ = leader.Wait()
		close(leaderDone)
	}()

	member := exec.Command("sleep", "60")
	member.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	if err := member.Start(); err != nil {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-leaderDone
		t.Fatalf("start group member: %v", err)
	}
	memberDone := make(chan struct{})
	go func() {
		_ = member.Wait()
		close(memberDone)
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-leaderDone
		<-memberDone
	})

	if got, err := syscall.Getpgid(member.Process.Pid); err != nil || got != pgid {
		t.Fatalf("member group = %d, %v; want the leader's group %d", got, err, pgid)
	}
	if err := stopProcessGroup(pgid); err != nil {
		t.Fatalf("stopProcessGroup() error = %v", err)
	}
	<-leaderDone
	<-memberDone
	if err := syscall.Kill(pgid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("group leader %d survives the group kill: %v", pgid, err)
	}
}
