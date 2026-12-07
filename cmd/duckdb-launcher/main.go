package main

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

type pathRule struct {
	path   string
	access uint64
}

func main() {
	if len(os.Args) < 2 {
		_, _ = fmt.Fprintln(os.Stderr, "DuckDB binary path is required")
		os.Exit(2)
	}
	if err := restrictFilesystem(os.Args[1]); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "sandbox DuckDB process: %v\n", err)
		os.Exit(1)
	}
	environment := append(os.Environ(),
		"HOME=/tmp/duckdb-temp",
		"XDG_CACHE_HOME=/tmp/duckdb-temp",
	)
	if err := syscall.Exec(os.Args[1], os.Args[1:], environment); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "execute DuckDB: %v\n", err)
		os.Exit(1)
	}
}

func restrictFilesystem(duckDBPath string) error {
	if err := os.MkdirAll("/tmp/duckdb-temp", 0o700); err != nil {
		return fmt.Errorf("create DuckDB temp directory: %w", err)
	}
	read := uint64(unix.LANDLOCK_ACCESS_FS_READ_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_DIR |
		unix.LANDLOCK_ACCESS_FS_EXECUTE)
	executable := uint64(unix.LANDLOCK_ACCESS_FS_READ_FILE |
		unix.LANDLOCK_ACCESS_FS_EXECUTE)
	readOnly := uint64(unix.LANDLOCK_ACCESS_FS_READ_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_DIR)
	temp := uint64(unix.LANDLOCK_ACCESS_FS_READ_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_DIR |
		unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_REMOVE_DIR |
		unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_DIR |
		unix.LANDLOCK_ACCESS_FS_MAKE_REG |
		unix.LANDLOCK_ACCESS_FS_TRUNCATE |
		unix.LANDLOCK_ACCESS_FS_REFER)
	handled := read |
		unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_REMOVE_DIR |
		unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_DIR |
		unix.LANDLOCK_ACCESS_FS_MAKE_REG |
		unix.LANDLOCK_ACCESS_FS_MAKE_SOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_FIFO |
		unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_CHAR |
		unix.LANDLOCK_ACCESS_FS_MAKE_SYM |
		unix.LANDLOCK_ACCESS_FS_REFER |
		unix.LANDLOCK_ACCESS_FS_TRUNCATE
	ruleset := unix.LandlockRulesetAttr{Access_fs: handled}
	fd, _, errno := unix.Syscall(
		unix.SYS_LANDLOCK_CREATE_RULESET,
		uintptr(unsafe.Pointer(&ruleset)),
		unsafe.Sizeof(ruleset),
		0,
	)
	if errno != 0 {
		return fmt.Errorf("create Landlock ruleset: %w", errno)
	}
	rulesetFD := int(fd)
	defer unix.Close(rulesetFD)

	rules := []pathRule{
		{path: "/", access: unix.LANDLOCK_ACCESS_FS_READ_DIR},
		{path: duckDBPath, access: executable},
		{path: "/lib", access: read},
		{path: "/lib64", access: read},
		{path: "/usr/lib", access: read},
		{path: "/usr/lib64", access: read},
		{path: "/usr", access: readOnly},
		{path: "/usr/share", access: readOnly},
		{path: "/sys", access: readOnly},
		{path: "/etc/ssl", access: readOnly},
		{path: "/etc", access: readOnly},
		{path: "/proc", access: readOnly},
		{path: "/dev", access: readOnly},
		{path: "/home/nonroot/.duckdb/extensions", access: readOnly},
		{path: "/tmp", access: temp},
	}
	for _, rule := range rules {
		parent, err := unix.Open(rule.path, unix.O_PATH|unix.O_CLOEXEC, 0)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("open sandbox path %q: %w", rule.path, err)
		}
		attr := unix.LandlockPathBeneathAttr{
			Allowed_access: rule.access,
			Parent_fd:      int32(parent),
		}
		_, _, ruleErrno := unix.Syscall6(
			unix.SYS_LANDLOCK_ADD_RULE,
			uintptr(rulesetFD),
			unix.LANDLOCK_RULE_PATH_BENEATH,
			uintptr(unsafe.Pointer(&attr)),
			0, 0, 0,
		)
		_ = unix.Close(parent)
		if ruleErrno != 0 {
			return fmt.Errorf("allow sandbox path %q: %w", rule.path, ruleErrno)
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("enable no-new-privileges: %w", err)
	}
	_, _, restrictErrno := unix.Syscall(
		unix.SYS_LANDLOCK_RESTRICT_SELF,
		uintptr(rulesetFD),
		0,
		0,
	)
	if restrictErrno != 0 {
		return fmt.Errorf("restrict process: %w", restrictErrno)
	}
	return nil
}
