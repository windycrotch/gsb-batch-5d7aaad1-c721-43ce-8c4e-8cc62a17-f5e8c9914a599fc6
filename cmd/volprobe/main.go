// volprobe: live check of volume handling on a real host (no GitHub needed).
// Starts a runner-image container under sysbox exactly like the daemon does:
//   - shared (managed, staged nosuid,nodev), extra volumes with modes (staged
//     ro/noexec), optionally the host docker socket (unsafe)
//   - repo + workflow slots, attached after start (as on JobStarted), repo with
//     a read-only mode to verify attach-time flags
//
// then checks everything from inside as uid 1001 and cleans up.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	dockerbackend "github.com/bigbadbyte/runbox/internal/runtime/docker"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

func main() {
	root := flag.String("root", "/srv/runbox-test", "base for shared/, repos/, workflows/, extra/")
	img := flag.String("image", "runbox-gha-runner:next", "runner image")
	ref := flag.String("workflow-ref", "bigbadbyte/lib-devops/.github/workflows/ci.yml@refs/heads/main", "simulated jobWorkflowRef")
	sock := flag.Bool("host-docker", false, "also mount the host docker socket (unsafe) and check it works")
	flag.Parse()
	ctx := context.Background()
	must := func(err error, what string) {
		if err != nil {
			fmt.Println("FAIL", what+":", err)
			os.Exit(1)
		}
	}
	dk, err := dockerbackend.NewDocker()
	must(err, "docker")
	st := runtime.HostStager{Dir: "/run/runbox/stage-probe"}
	stage := func(key, src string, f runtime.Flags) string {
		p, err := st.Stage(key, src, f)
		must(err, "stage "+key)
		return p
	}
	// extra source with an executable script
	must(os.MkdirAll(*root+"/extra", 0o755), "mkdir extra")
	must(os.WriteFile(*root+"/extra/tool.sh", []byte("#!/bin/sh\necho TOOL-RAN\n"), 0o755), "write tool")

	mounts := []runtime.VolumeMount{
		{Source: stage("probe-shared", *root+"/shared", runtime.Flags{NoSuid: true, NoDev: true}), Target: "/mnt/shared", Env: "RUNNER_SHARED_DIR"},
		{Source: stage("probe-rx", *root+"/extra", runtime.Flags{ReadOnly: true}), Target: "/opt/rx", ReadOnly: true},
		{Source: stage("probe-r", *root+"/extra", runtime.Flags{ReadOnly: true, NoExec: true}), Target: "/opt/r", ReadOnly: true},
	}
	if *sock {
		mounts = append(mounts, runtime.VolumeMount{Source: stage("probe-sock", "/var/run/docker.sock", runtime.Flags{NoExec: true}),
			Target: "/var/run/host-docker.sock"})
	}
	vols := []*runtime.JobVolume{
		{Kind: "repo", Base: *root + "/repos", Mount: "/mnt/repo", ReadOnly: true, M: runtime.HostMounter{}},
		{Kind: "workflow", Base: *root + "/workflows", Mount: "/mnt/workflow", M: runtime.HostMounter{}},
	}
	name := fmt.Sprintf("gha-volprobe-%d", time.Now().Unix())
	var slots []runtime.JobSlot
	for _, v := range vols {
		slot, err := v.PrepareSlot(name)
		must(err, "prepare "+v.Kind)
		slots = append(slots, runtime.JobSlot{Kind: v.Kind, Slot: slot, Mount: v.Mount})
	}
	defer func() {
		for _, v := range vols {
			_ = v.Release(name)
		}
		fmt.Println("slots released")
	}()
	owner := runtime.OwnerKey("volprobe", "probe")
	id, err := dk.Start(ctx, dockerbackend.Variant{OCIRuntime: "sysbox-runc"}, runtime.RunnerSpec{
		Name: name, Owner: owner, Profile: "volprobe", ScaleSet: "probe", Image: *img, Network: "runbox",
		CPUs: 1, MemoryMB: 1024, PidsLimit: 1024, Env: map[string]string{"ACTIONS_RUNNER_INPUT_JITCONFIG": "unused"}, Mounts: mounts, JobSlots: slots,
		Entrypoint: []string{"sleep", "300"}, // keep alive; the real entrypoint would exit on the fake JIT config
	})
	must(err, "start")
	defer func() {
		_ = dk.Remove(context.Background(), id, owner)
		fmt.Println("container removed")
		for _, m := range mounts {
			if strings.HasPrefix(m.Source, st.Dir) {
				_ = exec.Command("umount", m.Source).Run()
				_ = os.Remove(m.Source)
			}
		}
		fmt.Println("staging mounts removed")
	}()
	sh := func(user, script string) string {
		out, _ := exec.Command("docker", "exec", "-u", user, id, "bash", "-c", script).CombinedOutput()
		return strings.TrimSpace(string(out))
	}
	time.Sleep(3 * time.Second)
	pid, err := dk.Pid(ctx, id)
	must(err, "pid")
	wfKey, err := runtime.WorkflowKey("BigBadByte", "volprobe-repo", *ref)
	must(err, "workflow key")
	_, err = vols[0].Attach(name, []string{"BigBadByte", "volprobe-repo"}, pid)
	must(err, "attach repo")
	_, err = vols[1].Attach(name, wfKey, pid)
	must(err, "attach workflow")

	check := func(desc, user, script, want string) {
		got := sh(user, script)
		res := "PASS"
		if !strings.Contains(got, want) {
			res = "FAIL"
		}
		fmt.Printf("%s %-44s -> %s\n", res, desc, strings.ReplaceAll(got, "\n", " | "))
	}
	check("hook sees per-job volumes", "1001", "/usr/local/bin/runbox-job-started.sh", "job volumes ready")
	check("shared rw", "1001", "echo s > /mnt/shared/p && echo ok", "ok")
	check("shared nosuid,nodev", "1001", "findmnt -no OPTIONS /mnt/shared", "nosuid,nodev")
	check("extra rx: exec ok", "1001", "/opt/rx/tool.sh", "TOOL-RAN")
	check("extra rx: write denied", "1001", "touch /opt/rx/w 2>&1", "Read-only")
	check("extra r: exec denied", "1001", "/opt/r/tool.sh 2>&1", "Permission denied")
	check("extra r: root cannot remount exec", "0", "mount -o remount,bind,exec,rw /opt/r 2>&1; /opt/r/tool.sh 2>&1", "Permission denied")
	check("repo mode rx: write denied", "1001", "touch /mnt/repo/w 2>&1", "Read-only")
	check("repo idmapped ro", "1001", "findmnt -no OPTIONS /mnt/repo", "ro,")
	check("workflow rwx: write ok", "1001", "echo w >> /mnt/workflow/runs && echo ok", "ok")
	if *sock {
		check("host docker socket reachable (UNSAFE)", "0",
			"curl -s --unix-socket /var/run/host-docker.sock http://d/_ping", "OK")
		host, _ := os.Hostname()
		check("socket is the HOST daemon (sees host containers)", "0",
			"curl -s --unix-socket /var/run/host-docker.sock 'http://d/containers/json' | grep -c medo-db; "+
				"curl -s --unix-socket /var/run/host-docker.sock http://d/info | grep -o '\"Name\":\""+host+"\"'", host)
	}
}
