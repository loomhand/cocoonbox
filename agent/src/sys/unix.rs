//! The unix side of `sys`: thin wrappers over libc calls that std does not expose.

use std::ffi::{CStr, CString, OsStr};
use std::fs::{File, FileType, Metadata, Permissions};
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd};
use std::os::unix::ffi::OsStrExt;
use std::os::unix::fs::{MetadataExt, OpenOptionsExt, PermissionsExt};
use std::path::Path;

use tokio::process::{Child, Command};

use super::Listed;

const GROUP_BUF: usize = 16 << 10;

/// The process group of a child that [`new_group`] made its leader.
pub struct Tree(u32);

impl Tree {
    /// The group of `child`, spawned just now through [`new_group`].
    pub fn hold(child: &Child) -> io::Result<Self> {
        child
            .id()
            .map(Self)
            .ok_or_else(|| io::Error::other("the child has exited"))
    }

    /// Sends SIGKILL to every process in the group.
    pub fn kill(&self) -> io::Result<()> {
        self.signal(libc::SIGKILL)
    }

    /// Sends `signal` to every process in the group.
    pub fn signal(&self, signal: i32) -> io::Result<()> {
        let pgid = libc::pid_t::try_from(self.0).map_err(io::Error::other)?;
        // SAFETY: killpg takes plain integers and touches no memory owned by this process.
        let rc = unsafe { libc::killpg(pgid, signal) };
        if rc == 0 {
            Ok(())
        } else {
            Err(io::Error::last_os_error())
        }
    }
}

/// Sends `signal` to the process `pid`.
pub fn signal_process(pid: u32, signal: i32) -> io::Result<()> {
    let pid = libc::pid_t::try_from(pid).map_err(io::Error::other)?;
    // SAFETY: kill takes plain integers and touches no memory owned by this process.
    let rc = unsafe { libc::kill(pid, signal) };
    if rc == 0 {
        Ok(())
    } else {
        Err(io::Error::last_os_error())
    }
}

/// The bytes an unprivileged writer may still use on the filesystem holding `path`, and its size.
#[allow(
    clippy::useless_conversion,
    reason = "fsblkcnt_t is u32 on macOS and u64 on Linux"
)]
pub fn disk_space(path: &Path) -> io::Result<(u64, u64)> {
    let path = CString::new(path.as_os_str().as_bytes()).map_err(io::Error::other)?;
    let mut st = std::mem::MaybeUninit::<libc::statvfs>::uninit();
    // SAFETY: path is NUL-terminated, and statvfs writes st before the check below reads it.
    if unsafe { libc::statvfs(path.as_ptr(), st.as_mut_ptr()) } != 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: statvfs returned 0, so it filled st.
    let st = unsafe { st.assume_init() };
    let block = u64::from(st.f_frsize);
    Ok((
        u64::from(st.f_bavail) * block,
        u64::from(st.f_blocks) * block,
    ))
}

/// Opens `path` to read; a symlink at `path` fails the open.
pub fn open_nofollow(path: &Path) -> io::Result<File> {
    File::options()
        .read(true)
        .custom_flags(libc::O_NOFOLLOW)
        .open(path)
}

/// Opens a `rows` by `cols` pseudo-terminal: its non-blocking master end and its slave end, both close-on-exec.
#[cfg(target_os = "linux")]
pub fn openpty(rows: u16, cols: u16) -> io::Result<(OwnedFd, OwnedFd)> {
    // SAFETY: posix_openpt takes integer flags and returns a new descriptor or -1.
    let fd = unsafe {
        libc::posix_openpt(libc::O_RDWR | libc::O_NOCTTY | libc::O_CLOEXEC | libc::O_NONBLOCK)
    };
    if fd < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: posix_openpt just opened fd, and nothing else owns it.
    let master = unsafe { OwnedFd::from_raw_fd(fd) };
    // SAFETY: grantpt and unlockpt take the master descriptor this function owns.
    if unsafe { libc::grantpt(fd) != 0 || libc::unlockpt(fd) != 0 } {
        return Err(io::Error::last_os_error());
    }
    let mut name = [0 as libc::c_char; 64];
    // SAFETY: ptsname_r writes at most name.len() bytes, NUL included, into name.
    let rc = unsafe { libc::ptsname_r(fd, name.as_mut_ptr(), name.len()) };
    if rc != 0 {
        return Err(io::Error::from_raw_os_error(rc));
    }
    // SAFETY: ptsname_r left a NUL-terminated path in name.
    let slave = unsafe {
        libc::open(
            name.as_ptr(),
            libc::O_RDWR | libc::O_NOCTTY | libc::O_CLOEXEC,
        )
    };
    if slave < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: open just returned slave, and nothing else owns it.
    let slave = unsafe { OwnedFd::from_raw_fd(slave) };
    set_window(&master, rows, cols)?;
    Ok((master, slave))
}

/// Opens a `rows` by `cols` pseudo-terminal: its non-blocking master end and its slave end, both close-on-exec.
#[cfg(target_os = "macos")]
pub fn openpty(rows: u16, cols: u16) -> io::Result<(OwnedFd, OwnedFd)> {
    let (mut master, mut slave) = (-1, -1);
    let size = winsize(rows, cols);
    // SAFETY: openpty writes two descriptors through the first two pointers, takes no name buffer,
    // and only reads the terminal size.
    let rc = unsafe {
        libc::openpty(
            &mut master,
            &mut slave,
            std::ptr::null_mut(),
            std::ptr::null::<libc::termios>() as _,
            &raw const size as _,
        )
    };
    if rc != 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: openpty just opened both descriptors, and nothing else owns them.
    let (master, slave) = unsafe { (OwnedFd::from_raw_fd(master), OwnedFd::from_raw_fd(slave)) };
    for (fd, status) in [(&master, libc::O_NONBLOCK), (&slave, 0)] {
        // SAFETY: fcntl with integer arguments on a descriptor this function owns.
        let set = unsafe {
            let flags = libc::fcntl(fd.as_raw_fd(), libc::F_GETFL);
            flags >= 0
                && libc::fcntl(fd.as_raw_fd(), libc::F_SETFL, flags | status) == 0
                && libc::fcntl(fd.as_raw_fd(), libc::F_SETFD, libc::FD_CLOEXEC) == 0
        };
        if !set {
            return Err(io::Error::last_os_error());
        }
    }
    Ok((master, slave))
}

/// Sets the size of the terminal whose master end is `master`.
pub fn set_window(master: &impl AsRawFd, rows: u16, cols: u16) -> io::Result<()> {
    let size = winsize(rows, cols);
    // SAFETY: TIOCSWINSZ only reads the winsize the pointer refers to.
    let rc = unsafe { libc::ioctl(master.as_raw_fd(), libc::TIOCSWINSZ as _, &raw const size) };
    if rc == 0 {
        Ok(())
    } else {
        Err(io::Error::last_os_error())
    }
}

/// Makes the child of `cmd` a session leader with its stdin as the controlling terminal.
pub fn take_terminal(cmd: &mut Command) {
    // SAFETY: the hook runs in the forked child before exec and calls only setsid and ioctl,
    // which are async-signal-safe.
    unsafe {
        cmd.pre_exec(|| {
            if libc::setsid() < 0 || libc::ioctl(0, libc::TIOCSCTTY as _, 0) < 0 {
                return Err(io::Error::last_os_error());
            }
            Ok(())
        });
    }
}

/// Starts the child of `cmd` in a process group of its own, which a [`Tree`] ends as a whole.
pub fn new_group(cmd: &mut Command) -> &mut Command {
    cmd.process_group(0)
}

/// The file's permission bits.
pub fn mode(meta: &Metadata) -> u32 {
    meta.mode()
}

/// The change time in nanoseconds of the file at `path`, read from its `meta`.
pub fn ctime_ns(_path: &Path, meta: &Metadata) -> Option<i64> {
    Some(meta.ctime().saturating_mul(1_000_000_000) + meta.ctime_nsec())
}

/// Whether `file_type` is a link to a directory, which a walk does not keep; unix keeps every symlink.
pub fn is_dir_link(_file_type: &FileType) -> bool {
    false
}

/// None: on unix `/etc/os-release` or SystemVersion.plist names the release.
pub fn os_name() -> Option<String> {
    None
}

/// Opens the directory at `path` to read.
pub fn open_dir(path: &Path) -> io::Result<File> {
    File::open(path)
}

/// Renames the directory `from` to `to`, which must not exist: an existing `to` fails with `AlreadyExists` and stays.
pub fn rename_new(from: &Path, to: &Path) -> io::Result<()> {
    // rename(2) replaces only an empty directory, so the one just created claims the name
    std::fs::create_dir(to)?;
    std::fs::rename(from, to).inspect_err(|_| {
        let _ = std::fs::remove_dir(to);
    })
}

/// Sets the permission bits of `path` to `mode`.
pub fn set_mode(path: &Path, mode: u32) -> io::Result<()> {
    std::fs::set_permissions(path, Permissions::from_mode(mode & 0o7777))
}

/// Sets the permission bits of the open `file` to `mode`.
pub fn set_file_mode(file: &File, mode: u32) -> io::Result<()> {
    file.set_permissions(Permissions::from_mode(mode & 0o7777))
}

/// Creates the symlink `path` to `target`.
pub fn symlink(target: &Path, path: &Path) -> io::Result<()> {
    std::os::unix::fs::symlink(target, path)
}

/// Gives the child of `cmd` the default OOM score, so it does not inherit the protection of this service.
pub fn unprotect(cmd: &mut Command) {
    // SAFETY: the hook runs in the forked child before exec and calls only open, write and close,
    // which are async-signal-safe, on a NUL-terminated literal path.
    unsafe {
        cmd.pre_exec(|| {
            let fd = libc::open(c"/proc/self/oom_score_adj".as_ptr(), libc::O_WRONLY);
            if fd >= 0 {
                libc::write(fd, c"0".as_ptr().cast(), 1);
                libc::close(fd);
            }
            Ok(())
        });
    }
}

/// The id of the group `name` in the system's group database, which also holds directory groups; none when absent.
pub fn group_id(name: &str) -> Option<u32> {
    let name = CString::new(name).ok()?;
    // SAFETY: group holds only integers and pointers, for which all zeros is valid.
    let mut group: libc::group = unsafe { std::mem::zeroed() };
    let mut found = std::ptr::null_mut();
    let mut buf = vec![0; GROUP_BUF];
    // SAFETY: name is NUL-terminated, and group, buf and found are live for the call with buf's length passed.
    let rc = unsafe {
        libc::getgrnam_r(
            name.as_ptr(),
            &raw mut group,
            buf.as_mut_ptr(),
            buf.len(),
            &raw mut found,
        )
    };
    (rc == 0 && !found.is_null()).then_some(group.gr_gid)
}

/// Opens `path` relative to `dir` with openat2 `RESOLVE_BENEATH`: a `..`, absolute path or symlink that leaves `dir` fails with `EXDEV`.
#[cfg(target_os = "linux")]
pub fn open_beneath(dir: &File, path: &Path, directory: bool) -> io::Result<File> {
    let path = CString::new(path.as_os_str().as_bytes()).map_err(io::Error::other)?;
    // SAFETY: open_how holds only integers, for which all zeros is valid.
    let mut how: libc::open_how = unsafe { std::mem::zeroed() };
    how.flags = u64::try_from(open_flags(directory) | libc::O_CLOEXEC).map_err(io::Error::other)?;
    how.resolve = libc::RESOLVE_BENEATH;
    // SAFETY: path is NUL-terminated and how is a live open_how of the size passed; both outlive the call.
    let fd = unsafe {
        libc::syscall(
            libc::SYS_openat2,
            dir.as_raw_fd(),
            path.as_ptr(),
            &raw const how,
            size_of::<libc::open_how>(),
        )
    };
    if fd < 0 {
        return Err(io::Error::last_os_error());
    }
    let fd = libc::c_int::try_from(fd).map_err(io::Error::other)?;
    // SAFETY: openat2 returned a new descriptor that nothing else owns.
    Ok(unsafe { File::from_raw_fd(fd) })
}

/// Opens the relative `path` beneath `dir` with `O_NOFOLLOW_ANY`: a `..` that leaves `dir`, an absolute path or any symlink fails with `EXDEV`.
#[cfg(target_os = "macos")]
pub fn open_beneath(dir: &File, path: &Path, directory: bool) -> io::Result<File> {
    let rel = super::beneath(path)?;
    let rel = if rel.as_os_str().is_empty() {
        Path::new(".")
    } else {
        &rel
    };
    let path = CString::new(rel.as_os_str().as_bytes()).map_err(io::Error::other)?;
    // SAFETY: path is NUL-terminated and outlives the call; openat takes plain integers otherwise.
    let fd = unsafe {
        libc::openat(
            dir.as_raw_fd(),
            path.as_ptr(),
            open_flags(directory) | libc::O_CLOEXEC | libc::O_NOFOLLOW_ANY,
        )
    };
    if fd < 0 {
        let e = io::Error::last_os_error();
        return Err(if e.raw_os_error() == Some(libc::ELOOP) {
            io::Error::from_raw_os_error(libc::EXDEV)
        } else {
            e
        });
    }
    // SAFETY: openat returned a new descriptor that nothing else owns.
    Ok(unsafe { File::from_raw_fd(fd) })
}

/// A non-blocking, close-on-exec inotify instance, registered with the tokio reactor.
#[cfg(target_os = "linux")]
pub fn inotify() -> io::Result<tokio::io::unix::AsyncFd<File>> {
    // SAFETY: inotify_init1 takes flags only.
    let fd = unsafe { libc::inotify_init1(libc::IN_NONBLOCK | libc::IN_CLOEXEC) };
    if fd < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: inotify_init1 returned a new descriptor that nothing else owns.
    let file = unsafe { File::from_raw_fd(fd) };
    // SAFETY: the AsyncFd owns the File, so its descriptor stays open and the same until the AsyncFd drops.
    unsafe { tokio::io::unix::AsyncFd::register(file) }.map_err(io::Error::from)
}

/// Watches `path` for the events in `mask` on the inotify instance `fd`; returns the watch descriptor.
#[cfg(target_os = "linux")]
pub fn inotify_watch(fd: &impl AsRawFd, path: &Path, mask: u32) -> io::Result<i32> {
    let path = CString::new(path.as_os_str().as_bytes()).map_err(io::Error::other)?;
    // SAFETY: path is NUL-terminated and outlives the call.
    let wd = unsafe { libc::inotify_add_watch(fd.as_raw_fd(), path.as_ptr(), mask) };
    if wd < 0 {
        Err(io::Error::last_os_error())
    } else {
        Ok(wd)
    }
}

/// Drops the watch `wd` of the inotify instance `fd`; one the kernel already dropped is no error.
#[cfg(target_os = "linux")]
pub fn inotify_unwatch(fd: &impl AsRawFd, wd: i32) {
    // SAFETY: inotify_rm_watch takes plain integers.
    unsafe { libc::inotify_rm_watch(fd.as_raw_fd(), wd) };
}

/// The path the open file `fd` resolves to now.
#[cfg(target_os = "linux")]
pub fn fd_path(fd: &impl AsRawFd) -> Option<std::path::PathBuf> {
    std::fs::read_link(format!("/proc/self/fd/{}", fd.as_raw_fd())).ok()
}

/// The path the open file `fd` resolves to now.
#[cfg(target_os = "macos")]
pub fn fd_path(fd: &impl AsRawFd) -> Option<std::path::PathBuf> {
    let mut buf = vec![0u8; libc::PATH_MAX as usize];
    // SAFETY: F_GETPATH writes at most PATH_MAX bytes, NUL included, into buf, which lives for the call.
    let rc = unsafe { libc::fcntl(fd.as_raw_fd(), libc::F_GETPATH, buf.as_mut_ptr()) };
    if rc < 0 {
        return None;
    }
    let len = buf.iter().position(|b| *b == 0)?;
    Some(OsStr::from_bytes(&buf[..len]).into())
}

/// The entries of the open directory `dir`, read through its descriptor and not a path; a symlink is not followed.
pub fn list_dir(dir: &File) -> io::Result<Vec<Listed>> {
    // SAFETY: fcntl F_DUPFD_CLOEXEC takes integers and returns a new close-on-exec descriptor or -1.
    let fd = unsafe { libc::fcntl(dir.as_raw_fd(), libc::F_DUPFD_CLOEXEC, 0) };
    if fd < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: fdopendir takes over fd, which nothing else owns.
    let stream = unsafe { libc::fdopendir(fd) };
    if stream.is_null() {
        let e = io::Error::last_os_error();
        // SAFETY: fdopendir failed, so fd is still this function's to close.
        unsafe { libc::close(fd) };
        return Err(e);
    }
    let mut out = Vec::new();
    let read = loop {
        clear_errno();
        // SAFETY: stream is a live DIR from fdopendir.
        let entry = unsafe { libc::readdir(stream) };
        if entry.is_null() {
            let e = io::Error::last_os_error();
            break if e.raw_os_error() == Some(0) {
                Ok(())
            } else {
                Err(e)
            };
        }
        // SAFETY: readdir returned an entry whose d_name is NUL-terminated and valid until the next readdir.
        let name = unsafe { CStr::from_ptr((*entry).d_name.as_ptr()) };
        if name == c"." || name == c".." {
            continue;
        }
        // SAFETY: stat holds only integers, for which all zeros is valid.
        let mut st: libc::stat = unsafe { std::mem::zeroed() };
        // SAFETY: name is NUL-terminated and st is a live stat, both for the call.
        let found = unsafe {
            libc::fstatat(
                dir.as_raw_fd(),
                name.as_ptr(),
                &raw mut st,
                libc::AT_SYMLINK_NOFOLLOW,
            )
        } == 0;
        let kind = found.then(|| {
            (
                st.st_mode & libc::S_IFMT == libc::S_IFDIR,
                u64::try_from(st.st_size).unwrap_or(0),
            )
        });
        out.push(Listed {
            name: OsStr::from_bytes(name.to_bytes()).to_owned(),
            kind,
        });
    };
    // SAFETY: stream came from fdopendir and is closed once, which closes fd too.
    unsafe { libc::closedir(stream) };
    read.map(|()| out)
}

fn clear_errno() {
    // SAFETY: the errno location is valid for this thread, and readdir reads it next on the same thread.
    unsafe {
        #[cfg(target_os = "linux")]
        {
            *libc::__errno_location() = 0;
        }
        #[cfg(target_os = "macos")]
        {
            *libc::__error() = 0;
        }
    }
}

#[cfg(any(target_os = "linux", target_os = "macos"))]
fn open_flags(directory: bool) -> libc::c_int {
    if directory {
        libc::O_DIRECTORY
    } else {
        libc::O_RDONLY | libc::O_NONBLOCK
    }
}

fn winsize(rows: u16, cols: u16) -> libc::winsize {
    libc::winsize {
        ws_row: rows,
        ws_col: cols,
        ws_xpixel: 0,
        ws_ypixel: 0,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[cfg(target_os = "linux")]
    #[test]
    fn both_ends_of_a_pty_are_close_on_exec_from_the_start() {
        let (master, slave) = openpty(24, 80).unwrap();
        for fd in [master.as_raw_fd(), slave.as_raw_fd()] {
            // SAFETY: fcntl F_GETFD reads the flags of a descriptor this test owns.
            let flags = unsafe { libc::fcntl(fd, libc::F_GETFD) };
            assert!(
                flags >= 0 && flags & libc::FD_CLOEXEC != 0,
                "fd {fd}: {flags}"
            );
        }
    }

    #[test]
    fn group_id_reads_the_group_database() {
        assert_eq!(group_id("root").or_else(|| group_id("wheel")), Some(0));
        assert_eq!(group_id("no-such-group-cocoonbox"), None);
    }
}
