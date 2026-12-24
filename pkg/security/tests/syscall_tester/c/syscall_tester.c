#define _GNU_SOURCE
#include <stdio.h>
#include <stdlib.h>
#include <unistd.h>
#include <sys/ptrace.h>
#include <sys/syscall.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <string.h>
#include <stdint.h>
#include <sys/ioctl.h>
#include <sys/types.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/sysmacros.h>
#include <sys/fsuid.h>
#include <sys/mman.h>
#include <sys/prctl.h>
#include <fcntl.h>
#include <pthread.h>
#include <signal.h>
#include <errno.h>
#include <arpa/inet.h>
#include <netinet/in.h>
#include <netinet/ip.h>
#include <netinet/ip6.h>
#include <netinet/ip_icmp.h>
#include <netinet/icmp6.h>
#include <net/if.h>
#include <netdb.h>
#include <linux/un.h>
#include <linux/audit.h>
#include <linux/netlink.h>
#include <linux/prctl.h>
#include <linux/sched.h>
#include <linux/capability.h>
#include <err.h>
#include <limits.h>
#include <sys/time.h>
#include <sys/resource.h>
#include <stdatomic.h>

#ifndef CLONE_INTO_CGROUP
#define CLONE_INTO_CGROUP 0x200000000ULL
#endif

// The hermetic sysroot's glibc predates the memfd/sealing API (2.27); the
// kernel supports it, so use raw syscalls and UAPI values.
#ifndef MFD_ALLOW_SEALING
#define MFD_ALLOW_SEALING 0x0002U
#endif

#ifndef F_ADD_SEALS
#define F_ADD_SEALS (1024 + 9)
#define F_SEAL_SEAL 0x0001
#define F_SEAL_SHRINK 0x0002
#define F_SEAL_GROW 0x0004
#endif

// The hermetic glibc's setrlimit() issues the setrlimit syscall and its fexecve() execs
// /proc/self/fd/N; issue prlimit64 and execveat like current glibc does.
#ifndef SYS_execveat
#if defined(__x86_64__)
#define SYS_execveat 322
#elif defined(__aarch64__)
#define SYS_execveat 281
#endif
#endif

#ifndef AT_EMPTY_PATH
#define AT_EMPTY_PATH 0x1000
#endif

static int set_rlimit(int resource, const struct rlimit *rlim) {
    struct rlimit64 rlim64 = {
        .rlim_cur = rlim->rlim_cur == RLIM_INFINITY ? RLIM64_INFINITY : (rlim64_t)rlim->rlim_cur,
        .rlim_max = rlim->rlim_max == RLIM_INFINITY ? RLIM64_INFINITY : (rlim64_t)rlim->rlim_max,
    };
    return (int)syscall(SYS_prlimit64, 0, resource, &rlim64, NULL);
}

static int exec_fd(int fd, char *const argv[], char *const envp[]) {
    syscall(SYS_execveat, fd, "", argv, envp, AT_EMPTY_PATH);
    // Kernels before 3.19 (e.g. CentOS 7) have no execveat.
    if (errno == ENOSYS) {
        return fexecve(fd, argv, envp);
    }
    return -1;
}

// DD_TRACER_MEMFD_SEALS mirrors the seal set libdatadog applies
#ifndef DD_TRACER_MEMFD_SEALS
#define DD_TRACER_MEMFD_SEALS (F_SEAL_SHRINK | F_SEAL_GROW | F_SEAL_SEAL)
#endif

int ptrace_traceme() {
    int child = fork();
    if (child == 0) {
        ptrace(PTRACE_TRACEME, 0, NULL, NULL);
        raise(SIGSTOP);
        // Child process exits after being continued
        _exit(0);
    } else {
        wait(NULL);
        ptrace(PTRACE_CONT, child, 42, NULL);
        // Wait for child to exit
        wait(NULL);
    }
    return EXIT_SUCCESS;
}

int ptrace_attach() {
    int child = fork();
    if (child == 0) {
        sleep(3);
        _exit(0);
    } else {
        ptrace(PTRACE_ATTACH, child, 0, NULL);
        wait(NULL);
        sleep(3); // sleep here to let the agent resolve the pid namespace on procfs
        // Detach and terminate child process
        ptrace(PTRACE_DETACH, child, 0, NULL);
        kill(child, SIGTERM);
        wait(NULL);
    }
    return EXIT_SUCCESS;
}

int setrlimit_nofile() {
    struct rlimit rlim;
    rlim.rlim_cur = 1024;  // soft limit
    rlim.rlim_max = 2048;  // hard limit

    if (set_rlimit(RLIMIT_NOFILE, &rlim) < 0) {
        perror("setrlimit RLIMIT_NOFILE");
        return EXIT_FAILURE;
    }
    return EXIT_SUCCESS;
}

int setrlimit_nproc() {
    struct rlimit rlim;
    rlim.rlim_cur = 512;   // soft limit
    rlim.rlim_max = 1024;  // hard limit

    if (set_rlimit(RLIMIT_NPROC, &rlim) < 0) {
        perror("setrlimit RLIMIT_NPROC");
        return EXIT_FAILURE;
    }
    return EXIT_SUCCESS;
}

int prlimit64_stack(void) {
    struct rlimit64 rlim;
    rlim.rlim_cur = 1024;
    rlim.rlim_max = 2048;

    pid_t dummy_pid = fork();
    if (dummy_pid < 0) {
        perror("fork");
        return EXIT_FAILURE;
    }

    if (dummy_pid == 0) {
        sleep(30);
        return EXIT_SUCCESS;
    }

    if (prlimit64(dummy_pid, RLIMIT_STACK, &rlim, NULL) < 0) {
        perror("prlimit64 RLIMIT_STACK");
        kill(dummy_pid, SIGTERM);
        waitpid(dummy_pid, NULL, 0);
        return EXIT_FAILURE;
    }

    kill(dummy_pid, SIGTERM);
    waitpid(dummy_pid, NULL, 0);
    return EXIT_SUCCESS;
}

int setrlimit_core() {
    struct rlimit rlim;
    rlim.rlim_cur = 0;      // no core dumps
    rlim.rlim_max = 0;      // no core dumps

    if (set_rlimit(RLIMIT_CORE, &rlim) < 0) {
        perror("setrlimit RLIMIT_CORE");
        return EXIT_FAILURE;
    }
    return EXIT_SUCCESS;
}

int test_signal_sigusr(int child, int sig) {
    int do_fork = child == 0;
    if (do_fork) {
        child = fork();
        if (child == 0) {
            sleep(5);
            return EXIT_SUCCESS;
        }
    }

    int ret = kill(child, sig);
    if (ret < 0) {
        return ret;
    }

    if (do_fork)
        wait(NULL);

    return ret;
}

int test_signal_eperm(void) {
    int ppid = getpid();
    int child = fork();
    if (child == 0) {
        /* switch to user daemon */
        if (setuid(1)) {
            fprintf(stderr, "Failed to setuid 1 (%s)\n", strerror(errno));
            return EXIT_FAILURE;
        }
        kill(ppid, SIGKILL);
        sleep(1);
    } else {
        wait(NULL);
    }
    return EXIT_SUCCESS;
}

int test_signal(int argc, char **argv) {
    if (argc < 2) {
        fprintf(stderr, "%s: Please pass a test case in: sigusr, eperm, and an optional pid.\n", __FUNCTION__);
        return EXIT_FAILURE;
    }

    int pid = 0;
    if (argc > 2) {
        pid = atoi(argv[2]);
        if (pid < 1) {
            fprintf(stderr, "invalid pid: %s\n", argv[2]);
            return EXIT_FAILURE;
        }
    }

    if (!strcmp(argv[1], "sigusr1"))
        return test_signal_sigusr(pid, SIGUSR1);
    else if (!strcmp(argv[1], "sigusr2"))
        return test_signal_sigusr(pid, SIGUSR2);
    else if (!strcmp(argv[1], "eperm"))
        return test_signal_eperm();
    fprintf(stderr, "%s: Unknown argument: %s.\n", __FUNCTION__, argv[1]);
    return EXIT_FAILURE;
}

int test_splice() {
    const int fd = open("/tmp/splice_test", O_RDONLY | O_CREAT, 0700);
    if (fd < 0) {
        fprintf(stderr, "open failed");
        return EXIT_FAILURE;
    }

    int p[2];
    if (pipe(p)) {
        fprintf(stderr, "pipe failed");
        return EXIT_FAILURE;
    }

    loff_t offset = 1;
    splice(fd, 0, p[1], NULL, 1, 0);
    close(fd);
    sleep(5);
    remove("/tmp/splice_test");

    return EXIT_SUCCESS;
}

int test_setregid(int argc, char **argv) {
    if (setregid(1, 1) != 0) {
        fprintf(stderr, "setregid failed");
        return EXIT_FAILURE;
    }

    return EXIT_SUCCESS;
}

int test_setreuid(int argc, char **argv) {
    if (setreuid(1, 1) != 0) {
        fprintf(stderr, "setreuid failed");
        return EXIT_FAILURE;
    }

    return EXIT_SUCCESS;
}

int test_mkdirat(int argc, char **argv) {
    if (argc != 2) {
        fprintf(stderr, "%s: Please pass a path to mkdirat.\n", __FUNCTION__);
        return EXIT_FAILURE;
    }

    return mkdirat(0, argv[1], 0777);
}

int test_mkdirat_error(int argc, char **argv) {
    int ret = test_setregid(argc, argv);
    if (ret)
        return ret;

    ret = test_setreuid(argc, argv);
    if (ret)
        return ret;

    if ((ret = test_mkdirat(argc, argv)) == 0) {
        fprintf(stderr, "mkdirat succeeded even though we expected it to fail");
        return EXIT_FAILURE;
    }

    return EXIT_SUCCESS;
}

int test_process_set(int argc, char **argv) {
    if (argc != 4) {
        fprintf(stderr, "%s: Please pass a syscall name, real and effective id.\n", __FUNCTION__);
        return EXIT_FAILURE;
    }

    int real_id = atoi(argv[2]);
    int effective_id = atoi(argv[3]);

    char *subcmd = argv[1];

    int res;
    if (strcmp(subcmd, "setuid") == 0) {
        res = setuid(real_id);
    } else if (strcmp(subcmd, "setreuid") == 0) {
        res = setreuid(real_id, effective_id);
    } else if (strcmp(subcmd, "setresuid") == 0) {
        res = setresuid(real_id, effective_id, 0);
    } else if (strcmp(subcmd, "setfsuid") == 0) {
        res = setfsuid(real_id);
    } else if (strcmp(subcmd, "setgid") == 0) {
        res = setgid(real_id);
    } else if (strcmp(subcmd, "setregid") == 0) {
        res = setregid(real_id, effective_id);
    } else if (strcmp(subcmd, "setresgid") == 0) {
        res = setresgid(real_id, effective_id, 0);
    } else if (strcmp(subcmd, "setfsgid") == 0) {
        res = setfsgid(real_id);
    } else {
        fprintf(stderr, "Unknown subcommand `%s`\n", subcmd);
        return EXIT_FAILURE;
    }

    if (res != 0) {
        fprintf(stderr, "%s failed", subcmd);
        return EXIT_FAILURE;
    }

    return EXIT_SUCCESS;
}

// test_snapshot_credentials configures all four Uid/Gid values, then waits
// to be collected by the process snapshot. The test runs it with effective
// UID/GID zero so the filesystem IDs can be distinct from the other three.
int test_snapshot_credentials(int argc, char **argv) {
    if (argc != 9) {
        fprintf(stderr, "%s: Please pass real, effective, saved and filesystem UID and GID.\n", __FUNCTION__);
        return EXIT_FAILURE;
    }

    uid_t uid = (uid_t)atoi(argv[1]);
    uid_t euid = (uid_t)atoi(argv[2]);
    uid_t suid = (uid_t)atoi(argv[3]);
    uid_t fsuid = (uid_t)atoi(argv[4]);
    gid_t gid = (gid_t)atoi(argv[5]);
    gid_t egid = (gid_t)atoi(argv[6]);
    gid_t sgid = (gid_t)atoi(argv[7]);
    gid_t fsgid = (gid_t)atoi(argv[8]);

    if (setresgid(gid, egid, sgid) != 0) {
        perror("setresgid");
        return EXIT_FAILURE;
    }
    (void)setfsgid(fsgid);
    if (setfsgid(fsgid) != fsgid) {
        fprintf(stderr, "setfsgid failed\n");
        return EXIT_FAILURE;
    }
    if (setresuid(uid, euid, suid) != 0) {
        perror("setresuid");
        return EXIT_FAILURE;
    }
    (void)setfsuid(fsuid);
    if (setfsuid(fsuid) != fsuid) {
        fprintf(stderr, "setfsuid failed\n");
        return EXIT_FAILURE;
    }

    pause();
    return EXIT_SUCCESS;
}

int self_exec(int argc, char **argv) {
    if (argc < 2) {
        fprintf(stderr, "Please pass a command name\n");
        return EXIT_FAILURE;
    }

    execv("/proc/self/exe", argv + 1);

    return EXIT_SUCCESS;
}

int test_exec(int argc, char **argv) {
    if (argc < 2) {
        fprintf(stderr, "Please pass an executable path\n");
        return EXIT_FAILURE;
    }

    execv(argv[1], argv + 1);
    fprintf(stderr, "execv failed: %s\n", argv[1]);

    return EXIT_FAILURE;
}

void* connect_thread_ipv4(void *arg) {
    int s = socket(PF_INET, SOCK_STREAM, IPPROTO_TCP);
    connect(s, (struct sockaddr*)arg, sizeof(struct sockaddr));
    return NULL;
}

int test_accept_af_inet(int argc, char** argv) {
    pthread_t thread;

    if (argc != 5) {
        fprintf(stderr, "%s: please specify a valid command:\n", __FUNCTION__);
        fprintf(stderr, "Arg1: IP address where the socket should bind to\n");
        fprintf(stderr, "Arg2: IP address where the socket should connect to\n");
        fprintf(stderr, "Arg3: Port to bind\n");
        fprintf(stderr, "Arg4: Pass sockaddr_in <true/false>\n");
        return EXIT_FAILURE;
    }

    const char* bind_to = argv[1];
    const char* connect_to = argv[2];
    int port = atoi(argv[3]);

    struct sockaddr_in *sockAddrPtr = NULL;
    struct sockaddr_in sockAddr;
    memset(&sockAddr, 0, sizeof(struct sockaddr_in));

    socklen_t sockLen = sizeof(struct sockaddr_in);

    if (strcmp(argv[4], "true") == 0) {
        sockAddrPtr = &sockAddr;
    }

    int s;
    s = socket(PF_INET, SOCK_STREAM, IPPROTO_TCP);

    if (s < 0) {
        perror("socket");
        return EXIT_FAILURE;
    }

    int ip32 = 0;

    struct sockaddr_in bindAddr;
    memset(&bindAddr, 0, sizeof(struct sockaddr_in));
    bindAddr.sin_family = AF_INET;
    if (inet_pton(AF_INET, bind_to, &ip32) != 1) {
        perror("inet_pton bind_to");
        return EXIT_FAILURE;
    }

    bindAddr.sin_addr.s_addr = htonl(ip32);
    bindAddr.sin_port = htons(port);

    struct sockaddr_in connectAddr;
    memset(&connectAddr, 0, sizeof(struct sockaddr_in));
    connectAddr.sin_family = AF_INET;
    if (inet_pton(AF_INET, connect_to, &ip32) != 1) {
        perror("inet_pton connect_to");
        return EXIT_FAILURE;
    }

    connectAddr.sin_addr.s_addr = ip32;
    connectAddr.sin_port = htons(port);

    if (bind(s, (struct sockaddr*)&bindAddr, sizeof(struct sockaddr)) < 0) {
        close(s);
        perror("Failed to bind");
        return EXIT_FAILURE;
    }

    if (listen(s, 10) < 0) {
        close(s);
        perror("Failed to listen");
        return EXIT_FAILURE;
    }

    pthread_create(&thread, NULL, connect_thread_ipv4, (void*)&connectAddr);

    if (accept(s, (struct sockaddr*)sockAddrPtr, &sockLen) < 0) {
        perror("Failed to accept");
    }

    close(s);
    pthread_join(thread, NULL);
    return EXIT_SUCCESS;
}

void* connect_thread_ipv6(void *arg) {
    int s = socket(PF_INET6, SOCK_STREAM, IPPROTO_TCP);
    connect(s, (struct sockaddr_in6*)arg, sizeof(struct sockaddr_in6));

    return NULL;
}

int test_accept_af_inet6(int argc, char** argv) {
    pthread_t thread;

    if (argc != 5) {
        fprintf(stderr, "%s: please specify a valid command:\n", __FUNCTION__);
        fprintf(stderr, "Arg1: IP address where the socket should bind to\n");
        fprintf(stderr, "Arg2: IP address where the socket should connect to\n");
        fprintf(stderr, "Arg3: Port to bind\n");
        fprintf(stderr, "Arg4: Pass sockaddr_in <true/false>\n");
        return EXIT_FAILURE;
    }

    const char* bind_to = argv[1];
    const char* connect_to = argv[2];
    int port = atoi(argv[3]);

    struct sockaddr_in6 *sockAddrPtr = NULL;
    struct sockaddr_in6 sockAddr;
    memset(&sockAddr, 0, sizeof(struct sockaddr_in6));

    socklen_t sockLen = sizeof(struct sockaddr_in6);

    if (strcmp(argv[4], "true") == 0) {
        sockAddrPtr = &sockAddr;
    }

    int s;
    s = socket(PF_INET6, SOCK_STREAM, IPPROTO_TCP);

    if (s < 0) {
        perror("socket");
        return EXIT_FAILURE;
    }

    struct in6_addr ip6;

    struct sockaddr_in6 bindAddr;
    memset(&bindAddr, 0, sizeof(struct sockaddr_in6));
    bindAddr.sin6_family = AF_INET6;
    if (inet_pton(AF_INET6, bind_to, &ip6) != 1) {
        perror("inet_pton bind_to");
        return EXIT_FAILURE;
    }
    bindAddr.sin6_addr = ip6;
    bindAddr.sin6_port = htons(port);

    struct sockaddr_in6 connectAddr;
    memset(&connectAddr, 0, sizeof(struct sockaddr_in6));
    connectAddr.sin6_family = AF_INET6;
    if (inet_pton(AF_INET6, connect_to, &ip6) != 1) {
        perror("inet_pton connect_to");
        return EXIT_FAILURE;
    }
    connectAddr.sin6_addr = ip6;
    connectAddr.sin6_port = htons(port);

    if (bind(s, &bindAddr, sizeof(struct sockaddr_in6)) < 0) {
        close(s);
        perror("Failed to bind");
        return EXIT_FAILURE;
    }

    if (listen(s, 10) < 0) {
        close(s);
        perror("Failed to listen");
        return EXIT_FAILURE;
    }

    pthread_create(&thread, NULL, connect_thread_ipv6, (void*)&connectAddr);

    if (accept(s, (struct sockaddr*)sockAddrPtr, &sockLen) < 0) {
        perror("Failed to accept");
    }

    pthread_join(thread, NULL);
    close (s);
    return EXIT_SUCCESS;
}

int test_accept(int argc, char** argv) {
    if (argc <= 2) {
        fprintf(stderr, "Please specify an addr_type\n");
        return EXIT_FAILURE;
    }

    if(strcmp(argv[1],"AF_INET") == 0) {
        return test_accept_af_inet(argc - 1, argv + 1);
    } else if(strcmp(argv[1], "AF_INET6") == 0) {
        return test_accept_af_inet6(argc - 1, argv + 1);
    }

    return EXIT_FAILURE;
}

int test_bind_af_inet(int argc, char** argv) {

    if (argc < 3 || argc > 4) {
        fprintf(stderr, "%s: please specify a valid command:\n", __FUNCTION__);
        fprintf(stderr, "Arg1: an option for the addr in the list: any, custom_ip\n");
        fprintf(stderr, "Arg2: an option for the protocol in the list: tcp, udp\n");
        fprintf(stderr, "Arg3 (optional): port number (default: 4242)\n");
        return EXIT_FAILURE;
    }

    int port = 4242;
    if (argc == 4) {
        port = atoi(argv[3]);
        if (port <= 0 || port > 65535) {
            fprintf(stderr, "Invalid port number: %s\n", argv[3]);
            return EXIT_FAILURE;
        }
    }

    char* proto = argv[2];
    int s;
    if (!strcmp(proto, "udp"))
        s = socket(PF_INET, SOCK_DGRAM, IPPROTO_UDP);
    else
        s = socket(PF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (s < 0) {
        perror("socket");
        return EXIT_FAILURE;
    }

    struct sockaddr_in addr;
    memset(&addr, 0, sizeof(addr));
    addr.sin_family = AF_INET;

    char* ip = argv[1];
    if (!strcmp(ip, "any")) {
        addr.sin_addr.s_addr = htonl(INADDR_ANY);
    } else if (!strcmp(ip, "custom_ip")) {
        int ip32 = 0;
        if (inet_pton(AF_INET, "127.0.0.1", &ip32) != 1) {
            perror("inet_pton");
            return EXIT_FAILURE;
        }
        addr.sin_addr.s_addr = htonl(ip32);
    } else {
        fprintf(stderr, "Please specify an option in the list: any, broadcast, custom_ip\n");
        return EXIT_FAILURE;
    }

    addr.sin_port = htons(port);
    if (bind(s, (struct sockaddr*)&addr, sizeof(addr)) < 0) {
        perror("Failed to bind port");
        return EXIT_FAILURE;
    }

    close (s);
    return EXIT_SUCCESS;
}

int test_bind_af_inet6(int argc, char** argv) {
    int s = socket(AF_INET6, SOCK_STREAM, 0);
    if (s < 0) {
        perror("socket");
        return EXIT_FAILURE;
    }

    if (argc < 2 || argc > 3) {
        fprintf(stderr, "Please specify an option in the list: any, custom_ip\n");
        fprintf(stderr, "Arg2 (optional): port number (default: 4242)\n");
        return EXIT_FAILURE;
    }

    int port = 4242;
    if (argc == 3) {
        port = atoi(argv[2]);
        if (port <= 0 || port > 65535) {
            fprintf(stderr, "Invalid port number: %s\n", argv[2]);
            return EXIT_FAILURE;
        }
    }

    struct sockaddr_in6 addr;
    memset(&addr, 0, sizeof(addr));
    addr.sin6_family = AF_INET6;

    char* ip = argv[1];
    if (!strcmp(ip, "any")) {
        inet_pton(AF_INET6, "::", &addr.sin6_addr);
    } else if (!strcmp(ip, "custom_ip")) {
        inet_pton(AF_INET6, "1234:5678:90ab:cdef:0000:0000:1a1a:1337", &addr.sin6_addr);
    } else {
        fprintf(stderr, "Please specify an option in the list: any, broadcast, custom_ip\n");
        return EXIT_FAILURE;
    }

    addr.sin6_port = htons(port);
    if (bind(s, (struct sockaddr*)&addr, sizeof(addr)) < 0) {
        perror("Failed to bind port");
        return EXIT_FAILURE;
    }

    close(s);
    return EXIT_SUCCESS;
}

#define TEST_BIND_AF_UNIX_SERVER_PATH "/tmp/test_bind_af_unix"
int test_bind_af_unix(void) {
    int s = socket(AF_UNIX, SOCK_STREAM, 0);
    if (s < 0) {
        perror("socket");
        return EXIT_FAILURE;
    }

    unlink(TEST_BIND_AF_UNIX_SERVER_PATH);
    struct sockaddr_un addr;
    memset(&addr, 0, sizeof(addr));
    addr.sun_family = AF_UNIX;
    strncpy(addr.sun_path, TEST_BIND_AF_UNIX_SERVER_PATH, strlen(TEST_BIND_AF_UNIX_SERVER_PATH));
    int ret = bind(s, (struct sockaddr*)&addr, sizeof(addr));
    if (ret)
        perror("bind");

    close(s);
    unlink(TEST_BIND_AF_UNIX_SERVER_PATH);
    return EXIT_SUCCESS;
}

// test_socket: create a socket with the given domain/type/protocol and close it.
// Usage: syscall_tester socket <AF_INET|AF_INET6|AF_UNIX> <SOCK_STREAM|SOCK_DGRAM|SOCK_RAW> <IPPROTO_TCP|IPPROTO_UDP|IPPROTO_ICMP|0>
int test_socket(int argc, char** argv) {
    if (argc != 4) {
        fprintf(stderr, "%s: expected <domain> <type> <protocol>\n", __FUNCTION__);
        return EXIT_FAILURE;
    }

    int domain;
    if (!strcmp(argv[1], "AF_INET")) {
        domain = AF_INET;
    } else if (!strcmp(argv[1], "AF_INET6")) {
        domain = AF_INET6;
    } else if (!strcmp(argv[1], "AF_UNIX")) {
        domain = AF_UNIX;
    } else {
        fprintf(stderr, "invalid domain: %s\n", argv[1]);
        return EXIT_FAILURE;
    }

    int sock_type;
    if (!strcmp(argv[2], "SOCK_STREAM")) {
        sock_type = SOCK_STREAM;
    } else if (!strcmp(argv[2], "SOCK_DGRAM")) {
        sock_type = SOCK_DGRAM;
    } else if (!strcmp(argv[2], "SOCK_RAW")) {
        sock_type = SOCK_RAW;
    } else {
        fprintf(stderr, "invalid type: %s\n", argv[2]);
        return EXIT_FAILURE;
    }

    int protocol;
    if (!strcmp(argv[3], "IPPROTO_TCP")) {
        protocol = IPPROTO_TCP;
    } else if (!strcmp(argv[3], "IPPROTO_UDP")) {
        protocol = IPPROTO_UDP;
    } else if (!strcmp(argv[3], "IPPROTO_ICMP")) {
        protocol = IPPROTO_ICMP;
    } else if (!strcmp(argv[3], "0")) {
        protocol = 0;
    } else {
        fprintf(stderr, "invalid protocol: %s\n", argv[3]);
        return EXIT_FAILURE;
    }

    int fd = socket(domain, sock_type, protocol);
    if (fd < 0) {
        perror("socket");
        return EXIT_FAILURE;
    }
    close(fd);
    return EXIT_SUCCESS;
}

int test_bind(int argc, char** argv) {
    if (argc <= 1) {
        fprintf(stderr, "Please specify an addr_type\n");
        return EXIT_FAILURE;
    }

    char* addr_family = argv[1];
    if (!strcmp(addr_family, "AF_INET")) {
        return test_bind_af_inet(argc - 1, argv + 1);
    } else if  (!strcmp(addr_family, "AF_INET6")) {
        return test_bind_af_inet6(argc - 1, argv + 1);
    } else if  (!strcmp(addr_family, "AF_UNIX")) {
        return test_bind_af_unix();
    }

    fprintf(stderr, "Specified %s addr_type is not a valid one, try: AF_INET, AF_INET6 or AF_UNIX\n", addr_family);
    return EXIT_FAILURE;
}

int test_connect_af_inet(int argc, char** argv) {

    if (argc != 4 && argc != 5) {
        fprintf(stderr, "%s: please specify a valid command:\n", __FUNCTION__);
        fprintf(stderr, "Arg1: an option for the addr in the list: any, custom_ip\n");
        fprintf(stderr, "Arg2: an option for the protocol in the list: tcp, udp\n");
        fprintf(stderr, "Arg3: the port number to connect to\n");
        fprintf(stderr, "Arg4 (optional, udp only): the number of times the socket connects (default: 1)\n");
        return EXIT_FAILURE;
    }

    char* proto = argv[2];

    int count = 1;
    if (argc == 5) {
        count = atoi(argv[4]);
        if (count <= 0) {
            fprintf(stderr, "Invalid connect count: %s\n", argv[4]);
            return EXIT_FAILURE;
        }
        // connecting an already connected TCP socket fails with EISCONN
        if (count > 1 && strcmp(proto, "udp")) {
            fprintf(stderr, "A connect count is only supported with udp\n");
            return EXIT_FAILURE;
        }
    }

    int s;

    if (!strcmp(proto, "udp"))
        s = socket(PF_INET, SOCK_DGRAM, IPPROTO_UDP);
    else
        s = socket(PF_INET, SOCK_STREAM, IPPROTO_TCP);

    if (s < 0) {
        perror("socket");
        return EXIT_FAILURE;
    }

    struct sockaddr_in addr;
    memset(&addr, 0, sizeof(addr));
    addr.sin_family = AF_INET;

    char* ip = argv[1];
    if (!strcmp(ip, "any")) {
        addr.sin_addr.s_addr = htonl(INADDR_ANY);
    } else if (!strcmp(ip, "custom_ip")) {
        int ip32 = 0;
        if (inet_pton(AF_INET, "127.0.0.1", &ip32) != 1) {
            perror("inet_pton");
            return EXIT_FAILURE;
        }
        addr.sin_addr.s_addr = htonl(ip32);
    } else {
        fprintf(stderr, "Please specify an option in the list: any, broadcast, custom_ip\n");
        return EXIT_FAILURE;
    }

    addr.sin_port = htons(atoi(argv[3]));

    for (int i = 0; i < count; i++) {
        if (connect(s, (struct sockaddr*)&addr, sizeof(addr)) < 0) {
            close(s);
            perror("Failed to connect to port");
            return EXIT_FAILURE;
        }
    }

    close (s);
    return EXIT_SUCCESS;
}

int test_connect_af_inet6(int argc, char** argv) {

    if (argc != 4) {
        fprintf(stderr, "%s: please specify a valid command:\n", __FUNCTION__);
        fprintf(stderr, "Arg1: an option for the addr in the list: any, custom_ip\n");
        fprintf(stderr, "Arg2: an option for the protocol in the list: tcp, udp\n");
        fprintf(stderr, "Arg3: the port number to connect to\n");
        return EXIT_FAILURE;
    }

    char* proto = argv[2];
    int s;

    if (!strcmp(proto, "udp"))
        s = socket(AF_INET6, SOCK_DGRAM, IPPROTO_UDP);
    else
        s = socket(AF_INET6, SOCK_STREAM, IPPROTO_TCP);

    if (s < 0) {
        perror("socket");
        return EXIT_FAILURE;
    }

    struct sockaddr_in6 addr;
    memset(&addr, 0, sizeof(addr));
    addr.sin6_family = AF_INET6;

    char* ip = argv[1];
    if (!strcmp(ip, "any")) {
        inet_pton(AF_INET6, "::", &addr.sin6_addr);
    } else if (!strcmp(ip, "custom_ip")) {
        inet_pton(AF_INET6, "1234:5678:90ab:cdef:0000:0000:1a1a:1337", &addr.sin6_addr);
    } else {
        fprintf(stderr, "Please specify an option in the list: any, broadcast, custom_ip\n");
        return EXIT_FAILURE;
    }

    addr.sin6_port = htons(atoi(argv[3]));
    if (connect(s, (struct sockaddr*)&addr, sizeof(addr)) < 0) {
        close(s);
        perror("Failed to connect to port");
        return EXIT_FAILURE;
    }

    close(s);
    return EXIT_SUCCESS;
}

int test_connect_af_unix(int argc, char** argv) {
    if (argc != 4) {
        fprintf(stderr, "%s: please specify a valid command:\n", __FUNCTION__);
        fprintf(stderr, "Arg1: the path of the UNIX socket to connect to\n");
        fprintf(stderr, "Arg2: an option for the protocol in the list: tcp, udp\n");
        fprintf(stderr, "Note: the UNIX socket must be created before running this command so the port does not matter\n");
        return EXIT_FAILURE;
    }

    char *proto = argv[2];
    int s;
    if (!strcmp(proto, "tcp")) {
        s = socket(AF_UNIX, SOCK_STREAM, 0);
    } else if (!strcmp(proto, "udp")) {
        s = socket(AF_UNIX, SOCK_DGRAM, 0);
    } else {
        fprintf(stderr, "Please specify an option in the list: tcp, udp\n");
        return EXIT_FAILURE;
    }

    if (s < 0) {
        perror("socket");
        return EXIT_FAILURE;
    }

    char *socket_path = argv[1];
    struct sockaddr_un addr;
    memset(&addr, 0, sizeof(addr));
    addr.sun_family = AF_UNIX;

    if (strlen(socket_path) >= sizeof(addr.sun_path)) {
        close(s);
        fprintf(stderr, "Path too long for AF_UNIX socket\n");
        return EXIT_FAILURE;
    }
    strncpy(addr.sun_path, socket_path, sizeof(addr.sun_path) - 1);

    if (connect(s, (struct sockaddr*)&addr, sizeof(addr)) < 0) {
        close(s);
        perror("Failed to connect to AF_UNIX socket");
        return EXIT_FAILURE;
    }

    close(s);
    return EXIT_SUCCESS;
}


int test_connect(int argc, char** argv) {
    if (argc <= 1) {
        fprintf(stderr, "Please specify an addr_type\n");
        return EXIT_FAILURE;
    }

    char* addr_family = argv[1];
    if (!strcmp(addr_family, "AF_INET")) {
        return test_connect_af_inet(argc - 1, argv + 1);
    } else if  (!strcmp(addr_family, "AF_INET6")) {
        return test_connect_af_inet6(argc - 1, argv + 1);
    } else if (!strcmp(addr_family, "AF_UNIX")) {
        return test_connect_af_unix(argc - 1, argv + 1);
    }
    fprintf(stderr, "Specified %s addr_type is not a valid one, try: AF_INET or AF_INET6 \n", addr_family);
    return EXIT_FAILURE;
}

int test_forkexec(int argc, char **argv) {
    if (argc == 2) {
        char *subcmd = argv[1];
        if (strcmp(subcmd, "exec") == 0) {
            int child = fork();
            if (child == 0) {
                char *const args[] = {"syscall_tester", "fork", "mmap", NULL};
                execv("/proc/self/exe", args);
            } else if (child > 0) {
                wait(NULL);
            }
            return EXIT_SUCCESS;
        } else if (strcmp(subcmd, "mmap") == 0) {
            open("/dev/null", O_RDONLY);
            return EXIT_SUCCESS;
        }
    } else if (argc == 1) {
        int child = fork();
        if (child == 0) {
            open("/dev/null", O_RDONLY);
            return EXIT_SUCCESS;
        } else if (child > 0) {
            wait(NULL);
        }
        return EXIT_SUCCESS;
    } else {
        return EXIT_FAILURE;
    }

    return EXIT_SUCCESS;
}

int test_getchar(int argc, char **argv) {
    getchar();
    return EXIT_SUCCESS;
}

int test_open(int argc, char **argv) {
    if (argc < 2) {
        fprintf(stderr, "Please specify at least a file name \n");
        return EXIT_FAILURE;
    }

    for (int i = 1; i != argc; i++) {
        char *filename = argv[i];
        int fd = open(filename, O_RDONLY | O_CREAT, 0400);
        if (fd <= 0) {
            return EXIT_FAILURE;
        }
        close(fd);
    }

    return EXIT_SUCCESS;
}

int test_pipe_chown(void) {
    int fds[2] = { 0, 0 };

    if (pipe(fds)) {
        perror("pipe");
        return EXIT_FAILURE;
    }

    if (fchown(fds[0], 100, 200) || fchown(fds[1], 100, 200)) {
        perror("fchown");
        return EXIT_FAILURE;
    }
    close(fds[0]);
    close(fds[1]);

    return EXIT_SUCCESS;
}

int test_unlink(int argc, char **argv) {
    if (argc < 2) {
        fprintf(stderr, "Please specify at least a file name \n");
        return EXIT_FAILURE;
    }

    for (int i = 1; i != argc; i++) {
        if (unlink(argv[i]) < 0)
            return EXIT_FAILURE;
    }

    return EXIT_SUCCESS;
}

int usr2_received = 0;

void usr2_handler(int v) {
    usr2_received = 1;
}

int test_set_signal_handler(int argc, char** argv) {

    struct sigaction act;
    act.sa_handler = usr2_handler;
    act.sa_flags = 0;
    sigemptyset(&act.sa_mask);
    if (sigaction(SIGUSR2, &act, NULL) < 0) {
        return EXIT_FAILURE;
    }

    return EXIT_SUCCESS;
}

int test_wait_signal(int argc, char** argv) {
    while(!usr2_received) {
        sleep(1);
    }
    return EXIT_SUCCESS;
}

void *thread_exec(void *arg) {
    char **argv = (char **) arg;
    if (argv == NULL || argv[0] == NULL) {
        return NULL;
    }

    char *path_cpy = strdup(argv[0]);
    char *progname = basename(argv[0]);
    argv[0] = progname;

    execv(path_cpy, argv);
    return NULL;
}

int test_exec_in_pthread(int argc, char **argv) {
    if (argc <= 1) {
        return EXIT_FAILURE;
    }

    pthread_t thread;
    if (pthread_create(&thread, NULL, thread_exec, &argv[1]) < 0) {
        return EXIT_FAILURE;
    }
    pthread_join(thread, NULL);

    return EXIT_SUCCESS;
}

void *thread_coredump(void *arg) {
    // send the signal to the current thread only, so that the core is dumped by a thread that isn't the thread group leader
    syscall(SYS_tgkill, getpid(), syscall(SYS_gettid), SIGQUIT);
    return NULL;
}

int test_coredump_in_pthread(int argc, char **argv) {
    pthread_t thread;
    if (pthread_create(&thread, NULL, thread_coredump, NULL) != 0) {
        return EXIT_FAILURE;
    }
    pthread_join(thread, NULL);

    return EXIT_SUCCESS;
}

void *thread_wait_and_exec(void *arg) {
    getchar();
    return thread_exec(arg);
}

int test_leader_exit_pthread_exec(int argc, char **argv) {
    if (argc <= 1) {
        return EXIT_FAILURE;
    }

    pthread_t thread;
    if (pthread_create(&thread, NULL, thread_wait_and_exec, &argv[1]) < 0) {
        return EXIT_FAILURE;
    }
    if (pthread_detach(thread) != 0) {
        return EXIT_FAILURE;
    }
    pthread_exit(NULL);
}

int test_sleep(int argc, char **argv) {
    if (argc != 2) {
        fprintf(stderr, "%s: Please pass a duration in seconds.\n", __FUNCTION__);
        return EXIT_FAILURE;
    }
    int duration = atoi(argv[1]);
    if (duration <= 0) {
        fprintf(stderr, "Please specify at a valid sleep duration\n");
    }
    sleep(duration);

    return EXIT_SUCCESS;
}

int test_slow_cat(int argc, char **argv) {
    if (argc != 3) {
        fprintf(stderr, "%s: Please pass a duration in seconds, and a path.\n", __FUNCTION__);
        return EXIT_FAILURE;
    }

    int duration = atoi(argv[1]);
    int fd = open(argv[2], O_RDONLY);

    if (duration <= 0) {
        fprintf(stderr, "Please specify at a valid sleep duration\n");
    }
    sleep(duration);

    close(fd);

    return EXIT_SUCCESS;
}

int test_slow_write(int argc, char **argv) {
    if (argc != 4) {
        fprintf(stderr, "%s: Please pass a duration in seconds, a path, and a content.\n", __FUNCTION__);
        return EXIT_FAILURE;
    }

    int duration = atoi(argv[1]);
    int fd = open(argv[2], O_CREAT|O_WRONLY);

    if (duration <= 0) {
        fprintf(stderr, "Please specify at a valid sleep duration\n");
    }
    sleep(duration);

    write(fd, argv[3], strlen(argv[3]));

    close(fd);

    return EXIT_SUCCESS;
}

int test_memfd_create(int argc, char **argv) {
    if (argc < 2) {
        fprintf(stderr, "Please specify at least a file name \n");
        return EXIT_FAILURE;
    }

    for (int i = 1; i != argc; i++) {
        char *filename = argv[i];

        int fd = (int)syscall(SYS_memfd_create, filename, 0);
        if (fd <= 0) {
            err(1, "%s failed", "memfd_create");
        }

        const char *script = "#!/bin/bash\necho Hello, world!\n";

        FILE *stream = fdopen(fd, "w");
        if (stream == NULL){
            err(1, "%s failed", "fdopen");
        }
        if (fputs(script, stream) == EOF){
            err(1, "%s failed", "fputs");
        }

        char * const argv[] = {filename, NULL};
        char * const envp[] = {NULL};
        fflush(stream);
        if (exec_fd(fd, argv, envp) < 0){
            err(1, "%s failed", "exec");
        }

        fclose(stream);
    }

    return EXIT_SUCCESS;
}

int test_tracer_memfd(int argc, char **argv) {
    // TracerMetadata: ServiceName=test-service, ServiceEnv=test-env, ServiceVersion=1.0.0, ProcessTags=custom.tag:value
    // This is msgpack-encoded binary data
    const char tracer_data[] =
        "\x88"                              // fixmap with 8 entries
        "\xae" "schema_version" "\x00"      // "schema_version": 0
        "\xaf" "tracer_language" "\xa0"     // "tracer_language": "" (empty str)
        "\xae" "tracer_version" "\xa0"      // "tracer_version": "" (empty str)
        "\xa8" "hostname" "\xa0"            // "hostname": "" (empty str)
        "\xac" "service_name"
        "\xac" "test-service"
        "\xab" "service_env"
        "\xa8" "test-env"
        "\xaf" "service_version"
        "\xa5" "1.0.0"
        "\xac" "process_tags"
        "\xb0" "custom.tag:value";

    // Create memfd with tracer prefix and allow sealing
    int fd = (int)syscall(SYS_memfd_create, "datadog-tracer-info-12345678", MFD_ALLOW_SEALING);
    if (fd < 0) {
        err(1, "%s failed", "memfd_create");
    }

    // Write tracer metadata
    ssize_t written = write(fd, tracer_data, sizeof(tracer_data));
    if (written != sizeof(tracer_data)) {
        err(1, "%s failed: wrote %zd bytes, expected %lu", "write", written, sizeof(tracer_data));
    }

    // Seal the memfd the same way a real tracer does
    if (fcntl(fd, F_ADD_SEALS, DD_TRACER_MEMFD_SEALS) < 0) {
        err(1, "%s failed", "fcntl F_ADD_SEALS");
    }

    // Sleep briefly to allow userspace to read the metadata from /proc/PID/fd/FD
    // before the process exits and the fd is closed
    sleep(3);

    close(fd);
    return EXIT_SUCCESS;
}

int test_unshare_flags(int argc, char **argv) {
    if (argc < 2) {
        fprintf(stderr, "Please specify the unshare flags as an integer\n");
        return EXIT_FAILURE;
    }

    long flags = strtol(argv[1], NULL, 0);

    if (syscall(SYS_unshare, (int)flags) < 0) {
        perror("unshare");
        return EXIT_FAILURE;
    }

    return EXIT_SUCCESS;
}

int test_new_netns_exec(int argc, char **argv) {
    if (argc < 2) {
        fprintf(stderr, "Please specify at least an executable path\n");
        return EXIT_FAILURE;
    }

    if (unshare(CLONE_NEWNET)) {
        perror("unshare");
        return EXIT_FAILURE;
    }

    execv(argv[1], argv + 1);
    fprintf(stderr, "execv failed: %s\n", argv[1]);
    return EXIT_FAILURE;
}

// send_fd sends the file descriptor payload_fd over the unix socket sock_fd using SCM_RIGHTS.
static int send_fd(int sock_fd, int payload_fd) {
    char data = 'x';
    struct iovec io = {.iov_base = &data, .iov_len = 1};
    union {
        char buf[CMSG_SPACE(sizeof(int))];
        struct cmsghdr align;
    } u;
    memset(&u, 0, sizeof(u));

    struct msghdr msg = {0};
    msg.msg_iov = &io;
    msg.msg_iovlen = 1;
    msg.msg_control = u.buf;
    msg.msg_controllen = sizeof(u.buf);

    struct cmsghdr *cmsg = CMSG_FIRSTHDR(&msg);
    cmsg->cmsg_level = SOL_SOCKET;
    cmsg->cmsg_type = SCM_RIGHTS;
    cmsg->cmsg_len = CMSG_LEN(sizeof(int));
    memcpy(CMSG_DATA(cmsg), &payload_fd, sizeof(int));

    if (sendmsg(sock_fd, &msg, 0) < 0) {
        perror("sendmsg");
        return -1;
    }
    return 0;
}

// test_create_socket_send_fd creates a socket of the requested domain/type and sends it back to the
// parent over the unix socket inherited as fd 3 (via SCM_RIGHTS). The socket is created by this
// (child) process, so the cgroup/sock_create hook records this process's pid in sk_storage_pid.
int test_create_socket_send_fd(int argc, char **argv) {
    if (argc < 3) {
        fprintf(stderr, "Please specify a socket domain (ipv4/ipv6/unix) and type (tcp/udp)\n");
        return EXIT_FAILURE;
    }

    int domain;
    if (strcmp(argv[1], "ipv4") == 0) {
        domain = AF_INET;
    } else if (strcmp(argv[1], "ipv6") == 0) {
        domain = AF_INET6;
    } else if (strcmp(argv[1], "unix") == 0) {
        domain = AF_UNIX;
    } else {
        fprintf(stderr, "invalid domain: %s\n", argv[1]);
        return EXIT_FAILURE;
    }

    int type;
    if (strcmp(argv[2], "tcp") == 0) {
        type = SOCK_STREAM;
    } else if (strcmp(argv[2], "udp") == 0) {
        type = SOCK_DGRAM;
    } else {
        fprintf(stderr, "invalid type: %s\n", argv[2]);
        return EXIT_FAILURE;
    }

    int fd = socket(domain, type, 0);
    if (fd < 0) {
        perror("socket");
        return EXIT_FAILURE;
    }

    // fd 3 is the unix socket passed by the parent through which we send our socket fd
    if (send_fd(3, fd) < 0) {
        close(fd);
        return EXIT_FAILURE;
    }

    close(fd);
    return EXIT_SUCCESS;
}

// setns_from_path opens the nsfs file at path and joins the namespace it refers to.
static int setns_from_path(const char *path, int nstype) {
    int fd = open(path, O_RDONLY | O_CLOEXEC);
    if (fd < 0) {
        perror("open");
        return EXIT_FAILURE;
    }

    if (setns(fd, nstype) < 0) {
        perror("setns");
        close(fd);
        return EXIT_FAILURE;
    }

    close(fd);
    return EXIT_SUCCESS;
}

// setns_from_pidfd joins its own mount and network namespaces through a pidfd. With denied set it
// first drops its capabilities, so the kernel fails on the mount namespace before it validates the
// network one, and only that EPERM counts as a success.
static int setns_from_pidfd(int denied) {
    int fd = syscall(__NR_pidfd_open, getpid(), 0);
    if (fd < 0) {
        perror("pidfd_open");
        return EXIT_FAILURE;
    }

    if (denied && setuid(1) < 0) {
        perror("setuid");
        close(fd);
        return EXIT_FAILURE;
    }

    int ret = setns(fd, CLONE_NEWNS | CLONE_NEWNET);
    int err = errno;
    close(fd);

    if (denied) {
        if (ret == 0 || err != EPERM) {
            fprintf(stderr, "setns should have failed with EPERM, got %d (%s)\n", ret, strerror(err));
            return EXIT_FAILURE;
        }
        return EXIT_SUCCESS;
    }

    if (ret < 0) {
        fprintf(stderr, "setns: %s\n", strerror(err));
        return EXIT_FAILURE;
    }
    return EXIT_SUCCESS;
}

// Usage: syscall_tester setns <net|mnt|any|netns-roundtrip|pidfd|pidfd-denied>
int test_setns(int argc, char **argv) {
    if (argc < 2) {
        fprintf(stderr, "Usage: setns <net|mnt|any|netns-roundtrip|pidfd|pidfd-denied|mnt-unshared <path>>\n");
        return EXIT_FAILURE;
    }

    const char *mode = argv[1];

    if (strcmp(mode, "net") == 0) {
        return setns_from_path("/proc/self/ns/net", CLONE_NEWNET);
    }

    if (strcmp(mode, "mnt") == 0) {
        return setns_from_path("/proc/self/ns/mnt", CLONE_NEWNS);
    }

    // nstype 0 lets the kernel infer the namespace type from the file descriptor
    if (strcmp(mode, "any") == 0) {
        return setns_from_path("/proc/self/ns/net", 0);
    }

    if (strcmp(mode, "pidfd") == 0) {
        return setns_from_pidfd(0);
    }

    if (strcmp(mode, "pidfd-denied") == 0) {
        return setns_from_pidfd(1);
    }

    // Leave the current network namespace, then join it back through the file descriptor
    // held across the unshare: the reported netns must be the original one, not the new one.
    if (strcmp(mode, "netns-roundtrip") == 0) {
        int fd = open("/proc/self/ns/net", O_RDONLY | O_CLOEXEC);
        if (fd < 0) {
            perror("open");
            return EXIT_FAILURE;
        }

        if (unshare(CLONE_NEWNET) < 0) {
            perror("unshare");
            close(fd);
            return EXIT_FAILURE;
        }

        if (setns(fd, CLONE_NEWNET) < 0) {
            perror("setns");
            close(fd);
            return EXIT_FAILURE;
        }

        close(fd);
        return EXIT_SUCCESS;
    }

    // Leave the current mount namespace, then join the one at path, opened from the new namespace:
    // /proc/self/ns/mnt is then the unshared namespace itself
    if (strcmp(mode, "mnt-unshared") == 0 && argc >= 3) {
        if (unshare(CLONE_NEWNS) < 0) {
            perror("unshare");
            return EXIT_FAILURE;
        }
        return setns_from_path(argv[2], CLONE_NEWNS);
    }

    fprintf(stderr, "Unknown setns mode: %s\n", mode);
    return EXIT_FAILURE;
}

int test_network_flow_send_udp4(int argc, char **argv) {
    if (argc < 3) {
        fprintf(stderr, "Please specify the remote IP address and port\n");
        return EXIT_FAILURE;
    }

    int sockfd;
    struct sockaddr_in server_addr;
    const char *message = "DATA";

    // Create a DGRAM socket
    sockfd = socket(AF_INET, SOCK_DGRAM, 0);
    if (sockfd < 0) {
        fprintf(stderr, "Socket creation failed\n");
        return EXIT_FAILURE;
    }

    // Configure server address structure
    memset(&server_addr, 0, sizeof(server_addr));
    server_addr.sin_family = AF_INET;
    server_addr.sin_port = htons(atoi(argv[2]));
    server_addr.sin_addr.s_addr = inet_addr(argv[1]);

    // Send the message
    if (sendto(sockfd, message, strlen(message), 0, (struct sockaddr *)&server_addr, sizeof(server_addr)) < 0) {
        fprintf(stderr, "Failed to send data\n");
        close(sockfd);
        return EXIT_FAILURE;
    }

    printf("Message sent: %s\n", message);
    pid_t pid;

    // Get the process ID
    pid = getpid();
    printf("Process ID: %d\n", pid);

    // Close the socket
    close(sockfd);
    printf("Socket closed.\n");
    return EXIT_SUCCESS;
}

int test_chmod(int argc, char **argv) {
    if (argc != 3) {
        fprintf(stderr, "Please specify a file name and a mode\n");
        return EXIT_FAILURE;
    }

    const char *filename = argv[1];

    char *end;
    unsigned long mode = strtoul(argv[2], &end, 8);
    if (end == argv[2]) {
        fprintf(stderr, "Invalid mode: %s\n", argv[2]);
        return EXIT_FAILURE;
    } else if (*end != '\0') {
        fprintf(stderr, "Invalid mode: %s\n", argv[2]);
        return EXIT_FAILURE;
    } else if (errno == ERANGE && mode == ULONG_MAX) {
        fprintf(stderr, "Invalid mode: %s\n", argv[2]);
        return EXIT_FAILURE;
    } else if (mode > 0777) {
        fprintf(stderr, "Invalid mode: %s\n", argv[2]);
        return EXIT_FAILURE;
    }

    if (chmod(filename, mode) < 0) {
        perror("chmod");
        return EXIT_FAILURE;
    }

    return EXIT_SUCCESS;
}

// test_chmod_error chmods a path that must not exist; expects ENOENT (used by capture_all_errors test).
int test_chmod_error(int argc, char **argv) {
    if (argc < 2) {
        fprintf(stderr, "Please specify a file name\n");
        return EXIT_FAILURE;
    }

    if (chmod(argv[1], 0644) < 0) {
        if (errno != ENOENT) {
            fprintf(stderr, "chmod(%s) failed with errno %d, expected ENOENT\n", argv[1], errno);
            return EXIT_FAILURE;
        }
        return EXIT_SUCCESS;
    }

    fprintf(stderr, "chmod(%s) unexpectedly succeeded\n", argv[1]);
    return EXIT_FAILURE;
}

int test_chown(int argc, char **argv) {
    if (argc != 4) {
        fprintf(stderr, "Please specify a file name, a user ID, and a group ID\n");
        return EXIT_FAILURE;
    }

    const char *filename = argv[1];

    char *end;
    unsigned long owner = strtoul(argv[2], &end, 10);
    if (end == argv[2]) {
        fprintf(stderr, "Invalid user ID: %s\n", argv[2]);
        return EXIT_FAILURE;
    } else if (*end != '\0') {
        fprintf(stderr, "Invalid user ID: %s\n", argv[2]);
        return EXIT_FAILURE;
    } else if (errno == ERANGE && owner == ULONG_MAX) {
        fprintf(stderr, "Invalid user ID: %s\n", argv[2]);
        return EXIT_FAILURE;
    } else if ((uid_t)owner != owner) {
        fprintf(stderr, "Invalid user ID: %s\n", argv[2]);
        return EXIT_FAILURE;
    }


    unsigned long group = strtoul(argv[3], &end, 10);
    if (end == argv[3]) {
        fprintf(stderr, "Invalid group ID: %s\n", argv[3]);
        return EXIT_FAILURE;
    } else if (*end != '\0') {
        fprintf(stderr, "Invalid group ID: %s\n", argv[3]);
        return EXIT_FAILURE;
    } else if (errno == ERANGE && group == ULONG_MAX) {
        fprintf(stderr, "Invalid group ID: %s\n", argv[3]);
        return EXIT_FAILURE;
    } else if ((gid_t)group != group) {
        fprintf(stderr, "Invalid user ID: %s\n", argv[2]);
        return EXIT_FAILURE;
    }

    if (chown(filename, (uid_t)owner, (gid_t)group) < 0) {
        perror("chown");
        return EXIT_FAILURE;
    }

    return EXIT_SUCCESS;
}

int test_rename(int argc, char **argv) {
    if (argc != 3) {
        fprintf(stderr, "Please specify a source and a destination file name\n");
        return EXIT_FAILURE;
    }

    const char *oldpath = argv[1];
    const char *newpath = argv[2];

    if (rename(oldpath, newpath) < 0) {
        perror("rename");
        return EXIT_FAILURE;
    }

    return EXIT_SUCCESS;
}

int test_utimes(int argc, char **argv) {
    if (argc != 2) {
        fprintf(stderr, "Please specify a file name and a time\n");
        return EXIT_FAILURE;
    }

    const char *filename = argv[1];

    struct timeval times[2] = {0, 0};
    if (utimes(filename, times) < 0) {
        perror("utimes");
        return EXIT_FAILURE;
    }

    return EXIT_SUCCESS;
}

int test_link(int argc, char **argv) {
    if (argc != 3) {
        fprintf(stderr, "Please specify a source and a destination file name\n");
        return EXIT_FAILURE;
    }

    const char *oldpath = argv[1];
    const char *newpath = argv[2];

    if (link(oldpath, newpath) < 0) {
        perror("link");
        return EXIT_FAILURE;
    }

    return EXIT_SUCCESS;
}
int test_bind_and_listen(int argc, char **argv) {
    if (argc != 3) {
        fprintf(stderr, "%s: please pass a port and a protocol (tcp/udp)\n", __FUNCTION__);
        return EXIT_FAILURE;
    }
    int port = atoi(argv[1]);
    if (port <= 0 || port > 65535) {
        fprintf(stderr, "Invalid port: %s\n", argv[1]);
        return EXIT_FAILURE;
    }

    int sock_type = 0;
    const char *proto_str = argv[2];
    if (strcmp(proto_str, "tcp") == 0) {
        sock_type = SOCK_STREAM;
    } else if (strcmp(proto_str, "udp") == 0) {
        sock_type = SOCK_DGRAM;
    } else {
        fprintf(stderr, "Invalid protocol: %s. Use 'tcp' or 'udp'.\n", proto_str);
        return EXIT_FAILURE;
    }

    int s = socket(AF_INET, sock_type, 0);
    if (s < 0) {
        perror("socket");
        return EXIT_FAILURE;
    }

    int opt = 1;

    // REUSEADDR and REUSEPORT for the listening socket
    if (setsockopt(s, SOL_SOCKET, SO_REUSEPORT, &opt, sizeof(opt)) < 0) {
        perror("setsockopt SO_REUSEPORT");
        close(s);
        exit(EXIT_FAILURE);
    }
    if (setsockopt(s, SOL_SOCKET, SO_REUSEADDR, &opt, sizeof(opt)) < 0) {
        perror("setsockopt SO_REUSEADDR");
        close(s);
        exit(EXIT_FAILURE);
    }

    struct sockaddr_in addr;
    memset(&addr, 0, sizeof(addr));
    addr.sin_family = AF_INET;
    addr.sin_addr.s_addr = htonl(INADDR_ANY);
    addr.sin_port = htons(port);

    if (bind(s, (struct sockaddr *)&addr, sizeof(addr)) < 0) {
        perror("bind");
        close(s);
        return EXIT_FAILURE;
    }
    printf("PID: %d\n", getpid());
    fflush(stdout);  // Send Pid to GO and syncrhonize with it

    // If TCP, listen for incoming connections
    if (sock_type == SOCK_STREAM) {
        printf("Listening on port %d for TCP connections...\n", port);
        fflush(stdout);  // Send Pid to GO and syncrhonize with it

        if (listen(s, 10) < 0) {
            perror("listen");
            close(s);
            return EXIT_FAILURE;
        }

        // Accept one connection and read data
        int conn = accept(s, NULL, NULL);
        if (conn < 0) {
            perror("accept");
            close(s);
            return EXIT_FAILURE;
        }

        char buf[64];
        ssize_t r = read(conn, buf, sizeof(buf) - 1);
        if (r > 0) {
            buf[r] = '\0';
            printf("TCP received: %s\n", buf);
        }
        close(conn);

    // If UDP, just wait for a message
    } else {
        printf("Waiting on port %d for UDP connections...\n", port);
        fflush(stdout);  // Send Pid to GO and syncrhonize with it

        // Receive one message via UDP
        char buf[64];
        struct sockaddr_in src_addr;
        socklen_t src_len = sizeof(src_addr);
        ssize_t r = recvfrom(s, buf, sizeof(buf) - 1, 0,
                             (struct sockaddr *)&src_addr, &src_len);
        if (r > 0) {
            buf[r] = '\0';
            printf("UDP received: %s\n", buf);
        }
    }
    close(s);
    printf("Closing socket...\n");
    fflush(stdout);
    return EXIT_SUCCESS;
}

int test_connect_and_send(int argc, char **argv) {
    // Check arguments
    // port to send, protocol, listen port, client port
    if (argc != 5) {
        fprintf(stderr, "%s: please pass a port and a protocol (tcp/udp)\n", __FUNCTION__);
        return EXIT_FAILURE;
    }
    int port = atoi(argv[1]);
    if (port <= 0 || port > 65535) {
        fprintf(stderr, "Invalid port: %s\n", argv[1]);
        return EXIT_FAILURE;
    }
    int client_port = atoi(argv[4]);
    if (client_port <= 0 || client_port > 65535) {
        fprintf(stderr, "Invalid client port: %s\n", argv[4]);
        return EXIT_FAILURE;
    }

    // Port where the client will listen for incoming messages
    int listen_port = atoi(argv[3]);
    if (listen_port <= 0 || listen_port > 65535) {
        fprintf(stderr, "Invalid listen port: %s\n", argv[3]);
        return EXIT_FAILURE;
    }
    int sock_type = 0;
    const char *proto_str = argv[2];
    if (strcmp(proto_str, "tcp") == 0) {
        sock_type = SOCK_STREAM;
    } else if (strcmp(proto_str, "udp") == 0) {
        sock_type = SOCK_DGRAM;
    } else {
        fprintf(stderr, "Invalid protocol: %s. Use 'tcp' or 'udp'.\n", proto_str);
        return EXIT_FAILURE;
    }
    // Create a socket for the client to send a message to the server
    int s = socket(AF_INET, sock_type, 0);
    if (s < 0) {
        perror("socket");
        return EXIT_FAILURE;
    }
    // Client Socket to send a message to the server
    struct sockaddr_in server_addr = {
        .sin_family = AF_INET,
        .sin_port = htons(port),
        .sin_addr.s_addr = htonl(INADDR_LOOPBACK),
    };
    struct sockaddr_in client_addr = {
        .sin_family = AF_INET,
        .sin_port = htons(client_port),  // Use the specified client port
        .sin_addr.s_addr = htonl(INADDR_LOOPBACK),
    };
    // Setup RESUSEPORT to allow multiple clients to bind to the same port
    int opt = 1;
    if (setsockopt(s, SOL_SOCKET, SO_REUSEPORT, &opt, sizeof(opt)) < 0) {
        perror("setsockopt SO_REUSEPORT");
        close(s);
        return EXIT_FAILURE;
    }
    //Setup REUSEADDR to allow multiple clients to bind to the same port
    if (setsockopt(s, SOL_SOCKET, SO_REUSEADDR, &opt, sizeof(opt)) < 0) {
        perror("setsockopt SO_REUSEADDR");
        close(s);
        return EXIT_FAILURE;
    }
    // Bind the socket to force the port
    if (bind(s, (struct sockaddr *)&client_addr, sizeof(client_addr)) < 0) {
        perror("bind");
        close(s);
        return EXIT_FAILURE;
    }

    printf("PID: %d\n", getpid());
    fflush(stdout);  // Send Pid to GO and synchronize with it

    // Setup socket for communication with GO
    int s_listen = socket(AF_INET, sock_type, 0);
    if (s_listen < 0) {
        close(s);
        exit(EXIT_FAILURE);
    }
    // REUSEPORT and REUSEADDR for the listening socket
    if (setsockopt(s_listen, SOL_SOCKET, SO_REUSEPORT, &opt, sizeof(opt)) < 0) {
        perror("setsockopt SO_REUSEPORT (s_listen)");
        close(s_listen);
        close(s);
        exit(EXIT_FAILURE);
    }
    if (setsockopt(s_listen, SOL_SOCKET, SO_REUSEADDR, &opt, sizeof(opt)) < 0) {
        perror("setsockopt SO_REUSEADDR (s_listen)");
        close(s_listen);
        close(s);
        exit(EXIT_FAILURE);
    }
    struct sockaddr_in listen_addr = {
        .sin_family = AF_INET,
        .sin_port = htons(listen_port),
        .sin_addr.s_addr = htonl(INADDR_LOOPBACK),
    };
    if (bind(s_listen, (struct sockaddr *)&listen_addr, sizeof(listen_addr)) < 0) {
        perror("bind (server)");
        close(s_listen);
        close(s);
        exit(EXIT_FAILURE);
    }


    // --- TCP ---
    if (sock_type == SOCK_STREAM) {
        if (connect(s, (struct sockaddr *)&server_addr, sizeof(server_addr)) < 0) {
            perror("connect (client)");
            exit(EXIT_FAILURE);
        }
        const char *msg = "Hello from TCP client!";
        if (send(s, msg, strlen(msg), 0) < 0) {
            perror("send (client)");
            exit(EXIT_FAILURE);
        }

        if (listen(s_listen, 1) < 0) {
            perror("listen");
            exit(EXIT_FAILURE);
        }

        printf("Listening on port %d\n", listen_port);

        int conn = accept(s_listen, NULL, NULL);
        if (conn < 0) {
            perror("accept");
            close(s_listen);
            close(s);
            exit(EXIT_FAILURE);
        }

        char buf[1024];
        ssize_t len_udp = recv(conn, buf, sizeof(buf) - 1, 0);
        if (len_udp < 0) {
            perror("recv (server)");
            close(conn);
            close(s_listen);
            close(s);
            exit(EXIT_FAILURE);
        }

        // Close the socket
        close(conn);
        close(s);
        close(s_listen);
        printf("Closing TCP socket...\n");
        fflush(stdout);


    // --- UDP ---
    } else {
        const char *msg = "Hello from UDP client!";
        ssize_t sent = sendto(s, msg, strlen(msg), 0,
                                (struct sockaddr *)&server_addr, sizeof(server_addr));
        if (sent < 0) {
            perror("sendto");
            close(s);
            close(s_listen);
            return EXIT_FAILURE;
        }

        // Now wait before closing the socket
        printf("Waiting on port %d\n", listen_port);
        fflush(stdout);  // Send Pid to GO and synchronize with it

        // Receive one message via UDP
        char buf[64];
        struct sockaddr_in src_addr;
        socklen_t src_len = sizeof(src_addr);
        ssize_t r = recvfrom(s_listen, buf, sizeof(buf) - 1, 0,
                             (struct sockaddr *)&src_addr, &src_len);
        // Close the socket
        close(s);
        close(s_listen);
        printf("Closing UDP socket...\n");
        fflush(stdout);
    }
    return EXIT_SUCCESS;
}

int test_chroot(int argc, char **argv) {
    if (argc != 2) {
        fprintf(stderr, "Please specify a directory to change root to\n");
        return EXIT_FAILURE;
    }

    const char *new_root = argv[1];

    if (chroot(new_root)) {
        perror("chroot");
        return EXIT_FAILURE;
    }

    return EXIT_SUCCESS;
}

int test_acct(int argc, char **argv) {
    int err = acct(NULL);
    if (err) {
        perror("acct");
    }
    return err;
}

static int drop_cap_sys_ptrace() {
    struct __user_cap_header_struct header = {
        .version = _LINUX_CAPABILITY_VERSION_3,
    };
    struct __user_cap_data_struct data[_LINUX_CAPABILITY_U32S_3] = {};
    if (syscall(SYS_capget, &header, data)) {
        perror("capget");
        return -1;
    }
    data[CAP_TO_INDEX(CAP_SYS_PTRACE)].effective &= ~CAP_TO_MASK(CAP_SYS_PTRACE);
    data[CAP_TO_INDEX(CAP_SYS_PTRACE)].permitted &= ~CAP_TO_MASK(CAP_SYS_PTRACE);
    if (syscall(SYS_capset, &header, data)) {
        perror("capset");
        return -1;
    }
    return 0;
}

// reading the stat file of a process owned by another user goes through ptrace_may_access(PTRACE_MODE_NOAUDIT),
// which checks CAP_SYS_PTRACE with CAP_OPT_NOAUDIT: the read succeeds whether or not the check does.
// With drop-cap-sys-ptrace, CAP_SYS_PTRACE is dropped first so that the check fails.
int test_read_other_uid_proc_stat(int argc, char **argv) {
    if (argc > 1 && strcmp(argv[1], "drop-cap-sys-ptrace") == 0 && drop_cap_sys_ptrace()) {
        return EXIT_FAILURE;
    }

    // the child exits once the done pipe is closed: signaling it would check CAP_KILL, as it runs as another user
    int ready[2], done[2];
    if (pipe(ready) || pipe(done)) {
        perror("pipe");
        return EXIT_FAILURE;
    }

    pid_t child = fork();
    if (child < 0) {
        perror("fork");
        return EXIT_FAILURE;
    }

    if (child == 0) {
        close(ready[0]);
        close(done[1]);
        if (setresuid(65534, 65534, 65534)) {
            perror("setresuid");
            _exit(EXIT_FAILURE);
        }
        if (write(ready[1], "x", 1) != 1) {
            _exit(EXIT_FAILURE);
        }
        close(ready[1]);
        char c;
        while (read(done[0], &c, 1) > 0) {
        }
        _exit(EXIT_SUCCESS);
    }

    close(ready[1]);
    close(done[0]);

    int ret = EXIT_FAILURE;
    char c;
    if (read(ready[0], &c, 1) != 1) {
        fprintf(stderr, "child failed to change its uid\n");
        goto out;
    }

    char path[64];
    snprintf(path, sizeof(path), "/proc/%d/stat", child);
    int fd = open(path, O_RDONLY);
    if (fd < 0) {
        perror("open");
        goto out;
    }

    char buf[1024];
    if (read(fd, buf, sizeof(buf)) < 0) {
        perror("read");
    } else {
        ret = EXIT_SUCCESS;
    }
    close(fd);

out:
    close(ready[0]);
    close(done[1]);
    waitpid(child, NULL, 0);
    return ret;
}

// vfs_mknod gates character devices on capable(CAP_MKNOD), which targets the initial user namespace
int test_mknod_chardev(int argc, char **argv) {
    if (argc != 2) {
        fprintf(stderr, "Please specify a path for the character device\n");
        return EXIT_FAILURE;
    }

    unlink(argv[1]);
    if (mknod(argv[1], S_IFCHR | 0600, makedev(1, 3))) {
        perror("mknod");
    }
    unlink(argv[1]);

    return EXIT_SUCCESS;
}

// an AUDIT_USER message reaches netlink_capable(CAP_AUDIT_WRITE), which also targets the initial user namespace
int test_netlink_audit_user(int argc, char **argv) {
    int sock = socket(AF_NETLINK, SOCK_RAW, NETLINK_AUDIT);
    if (sock < 0) {
        perror("socket(NETLINK_AUDIT)");
        return EXIT_FAILURE;
    }

    struct {
        struct nlmsghdr hdr;
        char payload[8];
    } request = {0};
    request.hdr.nlmsg_len = NLMSG_LENGTH(sizeof(request.payload));
    request.hdr.nlmsg_type = AUDIT_USER;
    request.hdr.nlmsg_flags = NLM_F_REQUEST | NLM_F_ACK;
    request.hdr.nlmsg_seq = 1;

    struct sockaddr_nl dest = {0};
    dest.nl_family = AF_NETLINK;

    if (sendto(sock, &request, request.hdr.nlmsg_len, 0, (struct sockaddr *)&dest, sizeof(dest)) < 0) {
        perror("sendto(AUDIT_USER)");
    }

    close(sock);

    return EXIT_SUCCESS;
}

int test_pause(int argc, char **argv) {
    if (argc != 1) {
        fprintf(stderr, "Usage: %s\n", argv[0]);
        return EXIT_FAILURE;
    }

    pause();

    return EXIT_SUCCESS;
}

int test_prctl_setname(int argc, char **argv) {
    if (argc != 2) {
        fprintf(stderr, "Please specify a name to set\n");
        return EXIT_FAILURE;
    }

    const char *name = argv[1];

    if (prctl(PR_SET_NAME, name, 0, 0, 0) < 0) {
        perror("prctl(PR_SET_NAME)");
        return EXIT_FAILURE;
    }

    return EXIT_SUCCESS;
}

// Shared state for udploop between threads
static atomic_int udp_received = 0;
static atomic_int udp_running = 1;

struct udploop_args {
    int port;
};

void *udp_server_thread(void *arg) {
    struct udploop_args *args = (struct udploop_args *)arg;
    int port = args->port;
    int sockfd;
    struct sockaddr_in server_addr, client_addr;
    socklen_t client_len = sizeof(client_addr);
    char buffer[64];

    sockfd = socket(AF_INET, SOCK_DGRAM, 0);
    if (sockfd < 0) {
        perror("server socket");
        return NULL;
    }

    // Allow address reuse
    int opt = 1;
    setsockopt(sockfd, SOL_SOCKET, SO_REUSEADDR, &opt, sizeof(opt));

    // Set receive timeout to avoid blocking forever
    struct timeval tv;
    tv.tv_sec = 0;
    tv.tv_usec = 500000; // 500ms
    setsockopt(sockfd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));

    memset(&server_addr, 0, sizeof(server_addr));
    server_addr.sin_family = AF_INET;
    server_addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    server_addr.sin_port = htons(port);

    if (bind(sockfd, (struct sockaddr *)&server_addr, sizeof(server_addr)) < 0) {
        perror("server bind");
        close(sockfd);
        return NULL;
    }

    while (atomic_load(&udp_running)) {
        ssize_t n = recvfrom(sockfd, buffer, sizeof(buffer) - 1, 0,
                             (struct sockaddr *)&client_addr, &client_len);
        if (n > 0) {
            atomic_store(&udp_received, 1);
        }
        // On timeout (n < 0 && errno == EAGAIN), just loop
    }

    close(sockfd);
    return NULL;
}

void *udp_client_thread(void *arg) {
    struct udploop_args *args = (struct udploop_args *)arg;
    int port = args->port;
    int sockfd;
    struct sockaddr_in server_addr;
    const char *msg = "ping";

    sockfd = socket(AF_INET, SOCK_DGRAM, 0);
    if (sockfd < 0) {
        perror("client socket");
        return NULL;
    }

    memset(&server_addr, 0, sizeof(server_addr));
    server_addr.sin_family = AF_INET;
    server_addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    server_addr.sin_port = htons(port);

    while (atomic_load(&udp_running)) {
        sendto(sockfd, msg, strlen(msg), 0,
               (struct sockaddr *)&server_addr, sizeof(server_addr));
        sleep(1);
    }

    close(sockfd);
    return NULL;
}

#define NETWORK_PROBE_ECHO_ID 0x4242

static u_int16_t icmp_checksum(void *data, int len) {
    u_int32_t sum = 0;
    u_int16_t *p = data;

    for (; len > 1; len -= 2) {
        sum += *p++;
    }
    if (len == 1) {
        sum += *(u_int8_t *)p;
    }
    sum = (sum >> 16) + (sum & 0xffff);
    sum += (sum >> 16);

    return ~sum;
}

static int set_recv_timeout(int fd) {
    struct timeval tv = { .tv_sec = 1 };
    return setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
}

// network_probe_icmp_echo sends an ICMP echo request to the loopback address and returns 1 if the reply is received
static int network_probe_icmp_echo(int family) {
    int fd = socket(family, SOCK_RAW, family == AF_INET ? IPPROTO_ICMP : IPPROTO_ICMPV6);
    if (fd < 0) {
        return -1;
    }

    if (set_recv_timeout(fd) < 0) {
	close(fd);
	return -1;
    }

    struct sockaddr_storage addr = {};
    socklen_t addr_len;
    char req[64] = {};
    if (family == AF_INET) {
        struct sockaddr_in *sin = (struct sockaddr_in *)&addr;
        sin->sin_family = AF_INET;
        sin->sin_addr.s_addr = htonl(INADDR_LOOPBACK);
        addr_len = sizeof(*sin);

        struct icmphdr *icmp = (struct icmphdr *)req;
        icmp->type = ICMP_ECHO;
        icmp->un.echo.id = htons(NETWORK_PROBE_ECHO_ID);
        icmp->un.echo.sequence = htons(1);
        icmp->checksum = icmp_checksum(req, sizeof(req));
    } else {
        struct sockaddr_in6 *sin6 = (struct sockaddr_in6 *)&addr;
        sin6->sin6_family = AF_INET6;
        sin6->sin6_addr = in6addr_loopback;
        addr_len = sizeof(*sin6);

        // the checksum of ICMPv6 raw sockets is computed by the kernel
        struct icmp6_hdr *icmp6 = (struct icmp6_hdr *)req;
        icmp6->icmp6_type = ICMP6_ECHO_REQUEST;
        icmp6->icmp6_id = htons(NETWORK_PROBE_ECHO_ID);
        icmp6->icmp6_seq = htons(1);
    }

    if (sendto(fd, req, sizeof(req), 0, (struct sockaddr *)&addr, addr_len) < 0) {
        int ret = errno == ENOBUFS || errno == EPERM ? 0 : -1;
        close(fd);
        return ret;
    }

    // raw sockets also receive the echo requests looped back, skip them
    char buf[1500];
    for (int i = 0; i < 16; i++) {
        ssize_t n = recv(fd, buf, sizeof(buf), 0);
        if (n < 0) {
            break;
        }

        if (family == AF_INET) {
            struct iphdr *ip = (struct iphdr *)buf;
            size_t ip_len = ip->ihl * 4;
            struct icmphdr *icmp = (struct icmphdr *)(buf + ip_len);
            if ((size_t)n >= ip_len + sizeof(*icmp) && icmp->type == ICMP_ECHOREPLY && icmp->un.echo.id == htons(NETWORK_PROBE_ECHO_ID)) {
                close(fd);
                return 1;
            }
        } else {
            struct icmp6_hdr *icmp6 = (struct icmp6_hdr *)buf;
            if ((size_t)n >= sizeof(*icmp6) && icmp6->icmp6_type == ICMP6_ECHO_REPLY && icmp6->icmp6_id == htons(NETWORK_PROBE_ECHO_ID)) {
                close(fd);
                return 1;
            }
        }
    }

    close(fd);
    return 0;
}

// network_probe_udp6_dstopts sends an UDP datagram with an IPv6 Destination Options extension header
// to the loopback address and returns 1 if it is received
static int network_probe_udp6_dstopts() {
    int ret = -1;
    struct sockaddr_in6 addr = { .sin6_family = AF_INET6, .sin6_addr = in6addr_loopback };
    socklen_t addr_len = sizeof(addr);

    int rfd = socket(AF_INET6, SOCK_DGRAM, 0);
    int sfd = socket(AF_INET6, SOCK_DGRAM, 0);
    if (rfd < 0 || sfd < 0 || set_recv_timeout(rfd) < 0) {
        goto out;
    }

    if (bind(rfd, (struct sockaddr *)&addr, addr_len) < 0 || getsockname(rfd, (struct sockaddr *)&addr, &addr_len) < 0) {
        goto out;
    }

    // a single PadN option filling the 8 bytes of the header
    unsigned char dstopts[8] = { 0, 0, IP6OPT_PADN, 4, 0, 0, 0, 0 };
    if (setsockopt(sfd, IPPROTO_IPV6, IPV6_DSTOPTS, dstopts, sizeof(dstopts)) < 0) {
        goto out;
    }

    if (sendto(sfd, "DATA", 4, 0, (struct sockaddr *)&addr, addr_len) < 0) {
        ret = errno == ENOBUFS || errno == EPERM ? 0 : -1;
        goto out;
    }

    char buf[16];
    ret = recv(rfd, buf, sizeof(buf), 0) > 0 ? 1 : 0;

out:
    if (rfd >= 0) {
        close(rfd);
    }
    if (sfd >= 0) {
        close(sfd);
    }
    return ret;
}

int test_network_probe(int argc, char **argv) {
    if (argc != 2) {
        fprintf(stderr, "Usage: network-probe <icmp4|icmp6|udp6-dstopts>\n");
        return EXIT_FAILURE;
    }

    int ret;
    if (strcmp(argv[1], "icmp4") == 0) {
        ret = network_probe_icmp_echo(AF_INET);
    } else if (strcmp(argv[1], "icmp6") == 0) {
        ret = network_probe_icmp_echo(AF_INET6);
    } else if (strcmp(argv[1], "udp6-dstopts") == 0) {
        ret = network_probe_udp6_dstopts();
    } else {
        fprintf(stderr, "Unknown network probe: %s\n", argv[1]);
        return EXIT_FAILURE;
    }

    if (ret < 0) {
        printf("%s: error: %s\n", argv[1], strerror(errno));
    } else {
        printf("%s: %s\n", argv[1], ret ? "delivered" : "blocked");
    }

    return EXIT_SUCCESS;
}

int test_udploop(int argc, char **argv) {
    if (argc != 2) {
        fprintf(stderr, "Usage: udploop <port>\n");
        return EXIT_FAILURE;
    }

    int port = atoi(argv[1]);
    if (port <= 1024 || port > 65535) {
        fprintf(stderr, "Port must be between 1025 and 65535\n");
        return EXIT_FAILURE;
    }

    struct udploop_args args;
    args.port = port;

    pthread_t server_tid, client_tid;

    // Start server thread first
    if (pthread_create(&server_tid, NULL, udp_server_thread, &args) != 0) {
        perror("pthread_create server");
        return EXIT_FAILURE;
    }

    // Give server time to bind
    usleep(100000); // 100ms

    // Start client thread
    if (pthread_create(&client_tid, NULL, udp_client_thread, &args) != 0) {
        perror("pthread_create client");
        atomic_store(&udp_running, 0);
        pthread_join(server_tid, NULL);
        return EXIT_FAILURE;
    }

    // Main loop: check every second if we received packets
    while (1) {
        sleep(1);

        if (atomic_exchange(&udp_received, 0)) {
            printf("UDP_OK: received packet on port %d\n", port);
        } else {
            printf("UDP_FAIL: no packet received on port %d\n", port);
        }
        fflush(stdout);
    }

    // Never reached, but for completeness
    atomic_store(&udp_running, 0);
    pthread_join(server_tid, NULL);
    pthread_join(client_tid, NULL);

    return EXIT_SUCCESS;
}

int test_dnsloop(int argc, char **argv) {
    if (argc != 2) {
        fprintf(stderr, "Please specify a domain to resolve\n");
        return EXIT_FAILURE;
    }

    const char *domain = argv[1];
    struct addrinfo hints, *res;
    int status;

    memset(&hints, 0, sizeof(hints));
    hints.ai_family = AF_UNSPEC;     // Allow IPv4 or IPv6
    hints.ai_socktype = SOCK_STREAM; // TCP

    while (1) {
        status = getaddrinfo(domain, NULL, &hints, &res);
        if (status == 0) {
            printf("DNS_OK: %s resolved successfully\n", domain);
            freeaddrinfo(res);
        } else {
            printf("DNS_FAIL: %s failed: %s\n", domain, gai_strerror(status));
        }
        fflush(stdout);
        sleep(1);
    }

    return EXIT_SUCCESS;
}

// subreaper test: sets the current process as a subreaper, forks a child that
// forks a grandchild and immediately exits. The grandchild is reparented to the
// subreaper, performs 50 fork/exit cycles to stress the process cache, then
// opens the file given as argument.
// Usage: syscall_tester subreaper <filepath>
int test_subreaper(int argc, char **argv) {
    if (argc < 2) {
        fprintf(stderr, "Usage: subreaper <filepath>\n");
        return EXIT_FAILURE;
    }
    char *filepath = argv[1];

    if (prctl(PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) != 0) {
        perror("prctl PR_SET_CHILD_SUBREAPER");
        return EXIT_FAILURE;
    }

    pid_t child = fork();
    if (child < 0) {
        perror("fork (child)");
        return EXIT_FAILURE;
    }

    if (child == 0) {
        // child: fork a grandchild and exit immediately
        pid_t grandchild = fork();
        if (grandchild < 0) {
            perror("fork (grandchild)");
            _exit(EXIT_FAILURE);
        }
        if (grandchild == 0) {
            // Build a chain of 50 fork/exit: each process forks a child,
            // the parent exits, and the last child in the chain opens the file.
            // Every intermediate process is reparented to the subreaper.
            for (int i = 0; i < 50; i++) {
                pid_t p = fork();
                if (p < 0) {
                    // fork failed: this process opens the file instead
                    break;
                }
                if (p > 0) {
                    // parent: exit, child will be reparented to subreaper
                    _exit(EXIT_SUCCESS);
                }
                // child: continue the loop to fork the next level
            }

            // Wait for the previous process in the chain to exit and for
            // the kernel to complete reparenting before opening the file.
            sleep(1);

            int fd = open(filepath, O_RDONLY | O_CREAT, 0400);
            if (fd > 0)
                close(fd);

            _exit(EXIT_SUCCESS);
        }
        // child exits, grandchild will be reparented to the subreaper
        _exit(EXIT_SUCCESS);
    }

    // subreaper: wait for child, then wait for all reparented descendants.
    // With the fork/exit chain, every intermediate process is reparented to
    // this subreaper. We must stay alive and reap them all so that the last
    // child in the chain still has us as its parent when it opens the file.
    waitpid(child, NULL, 0);
    while (waitpid(-1, NULL, 0) > 0) {}

    return EXIT_SUCCESS;
}

// subreaper-with-var: sets the current process as a subreaper, forks an
// intermediate child which opens <trigger_file> (to fire a rule that sets an
// inherited process-scoped SECL variable), then forks a grandchild and exits.
// The grandchild waits for the kernel to complete reparenting onto the
// subreaper, then opens <check_file>. The intermediate is now gone from the
// grandchild's parent chain, so a rule reading the inherited variable on the
// <check_file> event must rely on a pre-reparent snapshot to still see the
// value set on the intermediate.
// Usage: syscall_tester subreaper-with-var <trigger_file> <check_file>
int test_subreaper_with_var(int argc, char **argv) {
    if (argc < 3) {
        fprintf(stderr, "Usage: subreaper-with-var <trigger_file> <check_file>\n");
        return EXIT_FAILURE;
    }
    char *trigger_file = argv[1];
    char *check_file = argv[2];

    if (prctl(PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) != 0) {
        perror("prctl PR_SET_CHILD_SUBREAPER");
        return EXIT_FAILURE;
    }

    pid_t child = fork();
    if (child < 0) {
        perror("fork (child)");
        return EXIT_FAILURE;
    }

    if (child == 0) {
        // intermediate: open trigger_file so the set-variable rule fires on
        // this process scope, then fork a grandchild and exit.
        int fd = open(trigger_file, O_RDONLY | O_CREAT, 0400);
        if (fd > 0)
            close(fd);

        // give the agent a moment to process the trigger event before we exit
        sleep(1);

        pid_t grandchild = fork();
        if (grandchild < 0) {
            perror("fork (grandchild)");
            _exit(EXIT_FAILURE);
        }
        if (grandchild == 0) {
            // grandchild: wait for the kernel reparenting to settle, then open
            // check_file so the inheritance-check rule evaluates against the
            // post-reparent process context.
            sleep(2);

            int gfd = open(check_file, O_RDONLY | O_CREAT, 0400);
            if (gfd > 0)
                close(gfd);

            _exit(EXIT_SUCCESS);
        }
        // intermediate exits; the kernel reparents grandchild onto the subreaper
        _exit(EXIT_SUCCESS);
    }

    // subreaper: wait for the intermediate, then reap the reparented grandchild
    waitpid(child, NULL, 0);
    while (waitpid(-1, NULL, 0) > 0) {}

    return EXIT_SUCCESS;
}

/* clone3 is not wrapped by glibc, call it directly. */
static pid_t sys_clone3(void *args, size_t size) {
    return (pid_t)syscall(__NR_clone3, args, size);
}

struct clone_args_with_cgroup {
    uint64_t flags;
    uint64_t pidfd;
    uint64_t child_tid;
    uint64_t parent_tid;
    uint64_t exit_signal;
    uint64_t stack;
    uint64_t stack_size;
    uint64_t tls;
    uint64_t set_tid;
    uint64_t set_tid_size;
    uint64_t cgroup;
};

// test_clone_into_cgroup forks a child directly into the given cgroup v2
// directory using clone3 + CLONE_INTO_CGROUP, then has the child open the
// given file with O_CREAT.
// Usage: syscall_tester process-clone-into-cgroup <cgroup_v2_dir> <file>
int test_clone_into_cgroup(int argc, char **argv) {
    if (argc < 3) {
        fprintf(stderr, "Usage: process-clone-into-cgroup <cgroup_v2_dir> <file>\n");
        return EXIT_FAILURE;
    }

    const char *cgroup_path = argv[1];
    const char *file_path = argv[2];

    int cgroup_fd = open(cgroup_path, O_RDONLY | O_DIRECTORY | O_CLOEXEC);
    if (cgroup_fd < 0) {
        perror("open cgroup");
        return EXIT_FAILURE;
    }

    struct clone_args_with_cgroup args = {
        .flags = CLONE_INTO_CGROUP,
        .exit_signal = SIGCHLD,
        .cgroup = (uint64_t)cgroup_fd,
    };

    pid_t pid = sys_clone3(&args, sizeof(args));
    if (pid < 0) {
        perror("clone3");
        close(cgroup_fd);
        return EXIT_FAILURE;
    }

    if (pid == 0) {
        int fd = open(file_path, O_RDONLY | O_CREAT, 0400);
        if (fd < 0) {
            _exit(EXIT_FAILURE);
        }
        close(fd);
        _exit(EXIT_SUCCESS);
    }

    close(cgroup_fd);

    int status = 0;
    if (waitpid(pid, &status, 0) < 0) {
        perror("waitpid");
        return EXIT_FAILURE;
    }
    if (!WIFEXITED(status) || WEXITSTATUS(status) != 0) {
        fprintf(stderr, "child failed: status=%d\n", status);
        return EXIT_FAILURE;
    }

    return EXIT_SUCCESS;
}

int main(int argc, char **argv) {
    setbuf(stdout, NULL);

    if (argc <= 1) {
        fprintf(stderr, "Please pass a command\n");
        return EXIT_FAILURE;
    }

    for (int i = 1; i < argc; i++) {
        char *cmd = argv[i];

        int last_arg;
        for (last_arg = i + 1; last_arg < argc; last_arg++) {
            if (strcmp(argv[last_arg], ";") == 0) {
                argv[last_arg] = NULL;
                break;
            }
        }

        int sub_argc = last_arg - i;
        char **sub_argv = argv + i;
        int exit_code = 0;

        if (strcmp(cmd, "check") == 0) {
            exit_code = EXIT_SUCCESS;
        } else if (strcmp(cmd, "ptrace-traceme") == 0) {
            exit_code = ptrace_traceme();
        } else if (strcmp(cmd, "ptrace-attach") == 0) {
            exit_code = ptrace_attach();
        } else if (strcmp(cmd, "setrlimit-nofile") == 0) {
            exit_code = setrlimit_nofile();
        } else if (strcmp(cmd, "setrlimit-nproc") == 0) {
            exit_code = setrlimit_nproc();
        } else if (strcmp(cmd, "prlimit64-stack") == 0) {
            exit_code = prlimit64_stack();
        } else if (strcmp(cmd, "setrlimit-core") == 0) {
            exit_code = setrlimit_core();
        } else if (strcmp(cmd, "pipe-chown") == 0) {
            exit_code = test_pipe_chown();
        } else if (strcmp(cmd, "signal") == 0) {
            exit_code = test_signal(sub_argc, sub_argv);
        } else if (strcmp(cmd, "splice") == 0) {
            exit_code = test_splice();
        } else if (strcmp(cmd, "mkdirat") == 0) {
            exit_code = test_mkdirat(sub_argc, sub_argv);
        } else if (strcmp(cmd, "mkdirat-error") == 0) {
            exit_code = test_mkdirat_error(sub_argc, sub_argv);
        } else if (strcmp(cmd, "process-credentials") == 0) {
            exit_code = test_process_set(sub_argc, sub_argv);
        } else if (strcmp(cmd, "snapshot-credentials") == 0) {
            exit_code = test_snapshot_credentials(sub_argc, sub_argv);
        } else if (strcmp(cmd, "self-exec") == 0) {
            exit_code = self_exec(sub_argc, sub_argv);
        } else if (strcmp(cmd, "accept") == 0) {
            exit_code = test_accept(sub_argc, sub_argv);
        } else if (strcmp(cmd, "bind") == 0) {
            exit_code = test_bind(sub_argc, sub_argv);
        } else if (strcmp(cmd, "connect") == 0) {
            exit_code = test_connect(sub_argc, sub_argv);
        } else if (strcmp(cmd, "socket") == 0) {
            exit_code = test_socket(sub_argc, sub_argv);
        } else if (strcmp(cmd, "fork") == 0) {
            exit_code = test_forkexec(sub_argc, sub_argv);
        } else if (strcmp(cmd, "set-signal-handler") == 0) {
            exit_code = test_set_signal_handler(sub_argc, sub_argv);
        } else if (strcmp(cmd, "wait-signal") == 0) {
            exit_code = test_wait_signal(sub_argc, sub_argv);
        } else if (strcmp(cmd, "setregid") == 0) {
            exit_code = test_setregid(sub_argc, sub_argv);
        } else if (strcmp(cmd, "setreuid") == 0) {
            exit_code = test_setreuid(sub_argc, sub_argv);
        } else if (strcmp(cmd, "getchar") == 0) {
            exit_code = test_getchar(sub_argc, sub_argv);
        } else if (strcmp(cmd, "open") == 0) {
            exit_code = test_open(sub_argc, sub_argv);
        } else if (strcmp(cmd, "unlink") == 0) {
            exit_code = test_unlink(sub_argc, sub_argv);
        } else if (strcmp(cmd, "exec") == 0) {
            exit_code = test_exec(sub_argc, sub_argv);
        } else if (strcmp(cmd, "exec-in-pthread") == 0) {
            exit_code = test_exec_in_pthread(sub_argc, sub_argv);
        } else if (strcmp(cmd, "coredump-in-pthread") == 0) {
            exit_code = test_coredump_in_pthread(sub_argc, sub_argv);
        } else if (strcmp(cmd, "leader-exit-pthread-exec") == 0) {
            exit_code = test_leader_exit_pthread_exec(sub_argc, sub_argv);
        } else if (strcmp(cmd, "sleep") == 0) {
            exit_code = test_sleep(sub_argc, sub_argv);
        } else if (strcmp(cmd, "fileless") == 0) {
            exit_code = test_memfd_create(sub_argc, sub_argv);
        } else if (strcmp(cmd, "tracer-memfd") == 0) {
            exit_code = test_tracer_memfd(sub_argc, sub_argv);
        } else if (strcmp(cmd, "new_netns_exec") == 0) {
            exit_code = test_new_netns_exec(sub_argc, sub_argv);
        } else if (strcmp(cmd, "create_socket_send_fd") == 0) {
            exit_code = test_create_socket_send_fd(sub_argc, sub_argv);
        } else if (strcmp(cmd, "unshare-flags") == 0) {
            exit_code = test_unshare_flags(sub_argc, sub_argv);
        } else if (strcmp(cmd, "setns") == 0) {
            exit_code = test_setns(sub_argc, sub_argv);
        } else if (strcmp(cmd, "slow-cat") == 0) {
            exit_code = test_slow_cat(sub_argc, sub_argv);
        } else if (strcmp(cmd, "slow-write") == 0) {
            exit_code = test_slow_write(sub_argc, sub_argv);
        } else if (strcmp(cmd, "network_flow_send_udp4") == 0) {
            exit_code = test_network_flow_send_udp4(sub_argc, sub_argv);
        } else if (strcmp(cmd, "network-probe") == 0) {
            exit_code = test_network_probe(sub_argc, sub_argv);
        } else if (strcmp(cmd, "chmod-error") == 0) {
            exit_code = test_chmod_error(sub_argc, sub_argv);
        } else if (strcmp(cmd, "chmod") == 0) {
            exit_code = test_chmod(sub_argc, sub_argv);
        } else if (strcmp(cmd, "chown") == 0) {
            exit_code = test_chown(sub_argc, sub_argv);
        } else if (strcmp(cmd, "rename") == 0) {
            exit_code = test_rename(sub_argc, sub_argv);
        } else if (strcmp(cmd, "utimes") == 0) {
            exit_code = test_utimes(sub_argc, sub_argv);
        } else if (strcmp(cmd, "link") == 0) {
            exit_code = test_link(sub_argc, sub_argv);
        } else if (strcmp(cmd, "bind-and-listen") == 0) {
            exit_code = test_bind_and_listen(sub_argc, sub_argv);
        } else if (strcmp(cmd, "connect-and-send") == 0) {
            exit_code = test_connect_and_send(sub_argc, sub_argv);
        } else if (strcmp(cmd, "chroot") == 0) {
            exit_code = test_chroot(sub_argc, sub_argv);
        } else if (strcmp(cmd, "mknod-chardev") == 0) {
            exit_code = test_mknod_chardev(sub_argc, sub_argv);
        } else if (strcmp(cmd, "netlink-audit-user") == 0) {
            exit_code = test_netlink_audit_user(sub_argc, sub_argv);
        } else if (strcmp(cmd, "acct") == 0) {
            exit_code = test_acct(sub_argc, sub_argv);
        } else if (strcmp(cmd, "read-other-uid-proc-stat") == 0) {
            exit_code = test_read_other_uid_proc_stat(sub_argc, sub_argv);
        } else if (strcmp(cmd, "pause") == 0) {
            exit_code = test_pause(sub_argc, sub_argv);
        } else if (strcmp(cmd, "prctl-setname") == 0) {
            exit_code = test_prctl_setname(sub_argc, sub_argv);
        } else if (strcmp(cmd, "udploop") == 0) {
            exit_code = test_udploop(sub_argc, sub_argv);
        } else if (strcmp(cmd, "dnsloop") == 0) {
            exit_code = test_dnsloop(sub_argc, sub_argv);
        } else if (strcmp(cmd, "subreaper") == 0) {
            exit_code = test_subreaper(sub_argc, sub_argv);
        } else if (strcmp(cmd, "subreaper-with-var") == 0) {
            exit_code = test_subreaper_with_var(sub_argc, sub_argv);
        } else if (strcmp(cmd, "process-clone-into-cgroup") == 0) {
            exit_code = test_clone_into_cgroup(sub_argc, sub_argv);
        } else {
            fprintf(stderr, "Unknown command: %s\n", cmd);
            exit_code = EXIT_FAILURE;
        }

        if (exit_code != EXIT_SUCCESS) {
            fprintf(stderr, "Command `%s` failed: %d (errno: %s)\n", cmd, exit_code, strerror(errno));
            return exit_code;
        }

        i = last_arg;
    }

    return EXIT_SUCCESS;
}
