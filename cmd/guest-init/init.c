// safepit-init is PID 1 of a Firecracker VM: /sbin/safepit-init in the image.
//
// It does what RunInit in internal/guest/initd_linux.go does, which stays for the
// images without this file: it mounts the minimal filesystems, sets the hostname,
// brings up lo, grows the root filesystem, and runs /sbin/guest-agent --init-child.
// Then it reaps orphans until the agent exits, and powers the VM off. Change both
// together: TestPID1 in internal/guest runs both and compares.
//
// PID 1 lives as long as the sandbox and is in every snapshot of it. In Go that is
// a second runtime, with its threads and its heap; here it is a few pages.
//
// Build: scripts/build-init.sh (static, musl).

#define _GNU_SOURCE
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <net/if.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/mount.h>
#include <sys/prctl.h>
#include <sys/reboot.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/sysmacros.h>
#include <sys/vfs.h>
#include <sys/wait.h>
#include <unistd.h>

#define AGENT "/sbin/guest-agent"

// The headers of the kernel are not part of musl.
#define EXT4_MAGIC 0xEF53
#define EXT4_RESIZE_FS _IOW('f', 16, uint64_t)

// Every character on the console is an exit of the VM: only what went wrong.
#define complain(...) dprintf(2, "safepit-init: " __VA_ARGS__)

static const struct {
	const char *source, *target, *type, *data;
	int optional; // only what runs in the sandbox may miss it, never the agent
} mounts[] = {
	{"proc", "/proc", "proc", "", 0},
	{"sysfs", "/sys", "sysfs", "", 0},
	{"devtmpfs", "/dev", "devtmpfs", "mode=0755", 0},
	{"devpts", "/dev/pts", "devpts", "mode=0620,ptmxmode=0666", 0},
	{"tmpfs", "/dev/shm", "tmpfs", "mode=1777,size=25%", 0},
	{"tmpfs", "/run", "tmpfs", "mode=0755,size=20%", 0},
	// For Docker (templates/docker); a guest kernel may have no cgroups.
	{"cgroup2", "/sys/fs/cgroup", "cgroup2", "nsdelegate", 1},
};

// What udev or a container runtime would make: devtmpfs only has device nodes.
static const char *const dev_links[][2] = {
	{"/proc/self/fd", "/dev/fd"},
	{"/proc/self/fd/0", "/dev/stdin"},
	{"/proc/self/fd/1", "/dev/stdout"},
	{"/proc/self/fd/2", "/dev/stderr"},
};

static int mount_all(void) {
	for (size_t i = 0; i < sizeof mounts / sizeof *mounts; i++) {
		int bad = mkdir(mounts[i].target, 0755) && errno != EEXIST;
		if (!bad)
			bad = mount(mounts[i].source, mounts[i].target, mounts[i].type, 0, mounts[i].data) && errno != EBUSY;
		if (bad && !mounts[i].optional) {
			complain("mount %s on %s: %s\n", mounts[i].type, mounts[i].target, strerror(errno));
			return -1;
		}
	}
	for (size_t i = 0; i < sizeof dev_links / sizeof *dev_links; i++) {
		if (symlink(dev_links[i][0], dev_links[i][1]) && errno != EEXIST) {
			complain("%s: %s\n", dev_links[i][1], strerror(errno));
			return -1;
		}
	}
	return 0;
}

// open_std makes sure that 0, 1 and 2 are open: without a console the kernel
// leaves them closed, and the next file would become the agent's stderr.
static void open_std(void) {
	int fd;
	do
		fd = open("/dev/null", O_RDWR);
	while (fd >= 0 && fd <= 2);
	if (fd > 2)
		close(fd);
}

// empty_dir removes what is in the directory open at fd, which it closes. It
// follows no links. It returns the first error, and goes on after it.
static int empty_dir(int fd) {
	DIR *dir = fdopendir(fd);
	int failed = 0, removed;
	if (!dir) {
		failed = errno;
		close(fd);
		return failed;
	}
	do { // again, as a directory that changes may leave names out
		removed = 0;
		rewinddir(dir);
		for (struct dirent *e; (e = readdir(dir));) {
			if (!strcmp(e->d_name, ".") || !strcmp(e->d_name, ".."))
				continue;
			int err = 0;
			if (unlinkat(fd, e->d_name, 0)) {
				err = errno;
				int sub = openat(fd, e->d_name, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
				if (sub >= 0) {
					err = empty_dir(sub);
					if (!unlinkat(fd, e->d_name, AT_REMOVEDIR))
						err = 0;
					else if (!err)
						err = errno;
				}
			}
			if (!err)
				removed = 1;
			else if (!failed)
				failed = err;
		}
	} while (removed);
	closedir(dir);
	return failed;
}

// empty_tmp makes dir an empty directory for everyone's temporary files, whatever
// the build of the image left there.
static void empty_tmp(const char *dir) {
	struct stat st;
	if (!lstat(dir, &st) && !S_ISDIR(st.st_mode))
		unlink(dir);
	mkdir(dir, 0755);
	int fd = open(dir, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
	int err = fd < 0 ? errno : empty_dir(fd);
	if (fd >= 0 && chmod(dir, 01777) && !err)
		err = errno;
	if (err)
		complain("%s: %s\n", dir, strerror(err));
}

// read_file returns the whole file as a string for free(), or NULL with errno.
static char *read_file(const char *path) {
	int fd = open(path, O_RDONLY | O_CLOEXEC);
	if (fd < 0)
		return NULL;
	char *text = NULL;
	size_t used = 0, room = 0;
	for (;;) {
		if (room - used < 2) {
			room = room ? 2 * room : 4096;
			char *more = realloc(text, room);
			if (!more)
				break;
			text = more;
		}
		ssize_t n = read(fd, text + used, room - used - 1);
		if (n < 0 && errno == EINTR)
			continue;
		if (n < 0)
			break;
		if (n == 0) {
			close(fd);
			text[used] = 0;
			return text;
		}
		used += (size_t)n;
	}
	int err = errno;
	close(fd);
	free(text);
	errno = err;
	return NULL;
}

// add_host appends "127.0.1.1 <hostname>" to /etc/hosts if that line is missing.
static void add_host(const char *hostname) {
	static const char path[] = "/etc/hosts", space[] = " \t\r\v\f";
	char want[512];
	int len = snprintf(want, sizeof want, "\n127.0.1.1 %s\n", hostname);
	char *text = read_file(path);
	if (!text && errno != ENOENT)
		goto fail;
	if (len >= (int)sizeof want) {
		errno = ENAMETOOLONG;
		goto fail;
	}
	size_t size = text ? strlen(text) : 0;
	int starts = !size || text[size - 1] == '\n'; // a line of its own already
	for (char *rest = text, *line; rest && (line = strsep(&rest, "\n"));) {
		line += strspn(line, space);
		size_t n = strlen(line);
		while (n && strchr(space, line[n - 1]))
			n--;
		if (n == (size_t)len - 2 && !memcmp(line, want + 1, n)) {
			free(text);
			return;
		}
	}
	int fd = open(path, O_CREAT | O_APPEND | O_WRONLY | O_CLOEXEC, 0644);
	if (fd < 0)
		goto fail;
	if (write(fd, want + starts, (size_t)(len - starts)) != len - starts)
		complain("%s: %s\n", path, strerror(errno));
	close(fd);
	free(text);
	return;
fail:
	complain("%s: %s\n", path, strerror(errno));
	free(text);
}

// loopback_up sets IFF_UP on lo, the only interface: the egress forwarder and the
// previews need it.
static int loopback_up(void) {
	struct ifreq ifr = {.ifr_name = "lo"};
	int fd = socket(AF_INET, SOCK_DGRAM | SOCK_CLOEXEC, 0);
	int bad = fd < 0 || ioctl(fd, SIOCGIFFLAGS, &ifr);
	if (!bad) {
		ifr.ifr_flags |= IFF_UP;
		bad = ioctl(fd, SIOCSIFFLAGS, &ifr);
	}
	if (bad)
		complain("bring up lo: %s\n", strerror(errno));
	if (fd >= 0)
		close(fd);
	return bad ? -1 : 0;
}

// grow_rootfs grows the mounted ext4 root to the size of its block device, online:
// the runtime made the disk as big as the sandbox's quota.
static void grow_rootfs(void) {
	const char *step = "open /";
	struct statfs fs;
	struct stat st;
	char path[64], *text = NULL;
	int fd = open("/", O_RDONLY | O_DIRECTORY | O_CLOEXEC);
	if (fd < 0)
		goto fail;
	step = "statfs /";
	if (fstatfs(fd, &fs) || fstat(fd, &st))
		goto fail;
	if (fs.f_type != EXT4_MAGIC || fs.f_bsize <= 0) {
		complain("grow rootfs: the root filesystem is not ext4 (type %#lx)\n", (unsigned long)fs.f_type);
		goto out;
	}
	snprintf(path, sizeof path, "/sys/dev/block/%u:%u/size", major(st.st_dev), minor(st.st_dev));
	step = path;
	if (!(text = read_file(path)))
		goto fail;
	uint64_t blocks = strtoull(text, NULL, 10) * 512 / (uint64_t)fs.f_bsize;
	step = "resize ext4";
	if (!ioctl(fd, EXT4_RESIZE_FS, &blocks))
		goto out;
fail:
	complain("grow rootfs, the sandbox keeps the template's size: %s: %s\n", step, strerror(errno));
out:
	free(text);
	if (fd >= 0)
		close(fd);
}

// set_env completes the environment the kernel gives PID 1, which is only HOME=/
// and TERM=linux: without PATH the agent finds no command by name.
static int set_env(void) {
	const char *home = getenv("HOME"), *path = getenv("PATH");
	if (!home || !strcmp(home, "/"))
		home = "/root";
	if (!path || !*path)
		path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin";
	return setenv("HOME", home, 1) || setenv("PATH", path, 1) ? -1 : 0;
}

// is_init_flag: --init and --init-child, with one dash or two, with =value or not.
static int is_init_flag(const char *arg) {
	if (*arg++ != '-')
		return 0;
	arg += *arg == '-';
	if (strncmp(arg, "init", 4))
		return 0;
	arg += strncmp(arg, "init-child", 10) ? 4 : 10;
	return !*arg || *arg == '=';
}

static volatile sig_atomic_t agent;

static void forward(int sig) {
	int err = errno;
	if (agent > 0)
		kill(agent, sig);
	errno = err;
}

// start_agent runs the agent with the arguments of PID 1. SIGTERM and SIGINT wait
// until there is a process to send them to.
static int start_agent(int argc, char **argv) {
	char **args = calloc((size_t)argc + 3, sizeof *args);
	if (!args)
		return -1;
	int n = 0;
	args[n++] = "guest-agent";
	for (int i = 1; i < argc; i++)
		if (!is_init_flag(argv[i]))
			args[n++] = argv[i];
	args[n] = "--init-child";

	sigset_t both, before;
	sigemptyset(&both);
	sigaddset(&both, SIGTERM);
	sigaddset(&both, SIGINT);
	sigprocmask(SIG_BLOCK, &both, &before);
	pid_t pid = fork();
	if (pid == 0) {
		sigprocmask(SIG_SETMASK, &before, NULL);
		execv(AGENT, args);
		complain("%s: %s\n", AGENT, strerror(errno));
		_exit(127);
	}
	if (pid > 0) {
		agent = pid;
		struct sigaction act = {.sa_handler = forward, .sa_flags = SA_RESTART};
		sigaction(SIGTERM, &act, NULL);
		sigaction(SIGINT, &act, NULL);
	}
	sigprocmask(SIG_SETMASK, &before, NULL);
	free(args);
	return pid > 0 ? 0 : -1;
}

int main(int argc, char **argv) {
	// Nodes know a sandbox by the name of its PID 1 (stopScript in
	// internal/node/rebuild.go), those of before this program too.
	prctl(PR_SET_NAME, "guest-agent");

	if (mount_all())
		return 1; // the kernel panics, and the VMM exits
	open_std();
	empty_tmp("/tmp");

	const char *hostname = "sandbox";
	int template = 0, resize = 0, named = 0;
	char *cmdline = read_file("/proc/cmdline");
	if (!cmdline)
		complain("/proc/cmdline: %s\n", strerror(errno));
	for (char *word = cmdline ? strtok(cmdline, " \t\r\n\v\f") : NULL; word; word = strtok(NULL, " \t\r\n\v\f")) {
		static const char name[] = "safepit.hostname=";
		if (!named && !strncmp(word, name, sizeof name - 1) && word[sizeof name - 1]) {
			hostname = word + sizeof name - 1;
			named = 1;
		}
		template |= !strcmp(word, "safepit.template=1");
		resize |= !strcmp(word, "safepit.resize=1");
	}
	if (sethostname(hostname, strlen(hostname)))
		complain("sethostname %s: %s\n", hostname, strerror(errno));
	if (!template) // its sandboxes get names of their own
		add_host(hostname);
	if (loopback_up())
		return 1;
	if (resize)
		grow_rootfs();
	free(cmdline);

	if (set_env() || start_agent(argc, argv)) {
		complain("start %s: %s\n", AGENT, strerror(errno));
		return 1;
	}
	for (;;) {
		pid_t pid = wait4(-1, NULL, 0, NULL);
		if (pid == agent || (pid < 0 && errno != EINTR))
			break;
		// Anything else was an orphan, now reaped.
	}
	sync();
	reboot(RB_POWER_OFF);
	complain("power off: %s\n", strerror(errno));
	return 1;
}
