// Static reproducer for the Sysbox proc-mount failure (rfc GHA-017 Context).
// Repeats bubblewrap's steps (strace of `bwrap --unshare-pid --ro-bind / /
// --proc /proc -- true`): new mount+pid namespaces, a fresh tmpfs, pivot_root
// into it, recursive bind of the old root to /newroot, then mount procfs on
// /newroot/proc. Under sysbox-runc (CE 0.7.1, kernel 6.8.0) the last step
// fails with ENOENT (sysbox-fs: "Error during syscall mount processing ...
// Error receiving first-child pid: EOF"); under runc and on the host it works.
// Mode "bind" uses a bind of / instead of a fresh tmpfs as the pivot target:
// that works under Sysbox too.
//
//   gcc -static -O2 -o repro repro.c
//   docker run --rm --runtime sysbox-runc -v $PWD/repro:/repro:ro debian /repro tmpfs  # FAIL mount proc: ENOENT
//   docker run --rm --runtime sysbox-runc -v $PWD/repro:/repro:ro debian /repro bind   # OK
//   docker run --rm --runtime runc --cap-add SYS_ADMIN --security-opt seccomp=unconfined \
//     --security-opt apparmor=unconfined -v $PWD/repro:/repro:ro debian /repro tmpfs     # OK
#define _GNU_SOURCE
#include <errno.h>
#include <sched.h>
#include <stdio.h>
#include <string.h>
#include <sys/mount.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <sys/wait.h>
#include <unistd.h>

static int step(const char *what, long rc) {
	if (rc != 0) {
		printf("FAIL %s: %s\n", what, strerror(errno));
		return 1;
	}
	return 0;
}

static int child(int fresh) {
	if (step("make / slave", mount(NULL, "/", NULL, MS_REC | MS_SLAVE, NULL))) return 1;
	const char *base = "/tmp";
	if (fresh) {
		if (step("tmpfs on /tmp", mount("tmpfs", "/tmp", "tmpfs", MS_NOSUID | MS_NODEV, NULL))) return 1;
	} else {
		mkdir("/tmp/b", 0755);
		if (step("bind / on /tmp/b", mount("/", "/tmp/b", NULL, MS_BIND | MS_REC, NULL))) return 1;
		base = "/tmp/b";
	}
	if (step("chdir base", chdir(base))) return 1;
	mkdir("newroot", 0755);
	if (step("bind newroot", mount("newroot", "newroot", NULL, MS_BIND | MS_REC, NULL))) return 1;
	mkdir("oldroot", 0755);
	if (step("pivot_root", syscall(SYS_pivot_root, base, "oldroot"))) return 1;
	if (step("chdir /", chdir("/"))) return 1;
	if (step("rbind old root to /newroot", mount("/oldroot/", "/newroot/", NULL, MS_BIND | MS_REC, NULL))) return 1;
	if (step("mount proc", mount("proc", "/newroot/proc", "proc", MS_NOSUID | MS_NODEV | MS_NOEXEC, NULL))) return 1;
	printf("OK proc mounted (%s pivot target)\n", fresh ? "fresh tmpfs" : "bind of /");
	return 0;
}

int main(int argc, char **argv) {
	int fresh = !(argc > 1 && strcmp(argv[1], "bind") == 0);
	if (step("unshare", unshare(CLONE_NEWNS | CLONE_NEWPID))) return 1;
	pid_t pid = fork();
	if (pid == 0) return child(fresh);
	int st;
	waitpid(pid, &st, 0);
	return WEXITSTATUS(st);
}
