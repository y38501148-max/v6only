use std::{
    io,
    path::{Path, PathBuf},
    ptr,
};
use windows_sys::{
    core::w,
    Win32::{
        Foundation::ERROR_SERVICE_DOES_NOT_EXIST,
        System::Services::{
            CloseServiceHandle, OpenSCManagerW, OpenServiceW, QueryServiceStatus, SC_HANDLE,
            SC_MANAGER_CONNECT, SERVICE_QUERY_STATUS, SERVICE_STATUS, SERVICE_STOPPED,
        },
    },
};

// The desktop may live on a locked data volume. MSI keeps the service and
// its helpers together under Program Files, even if SCM registration is lost.
pub fn runtime_dir() -> Result<PathBuf, String> {
    use winreg::{
        enums::{HKEY_LOCAL_MACHINE, KEY_QUERY_VALUE, KEY_WOW64_64KEY},
        RegKey,
    };
    let dir = RegKey::predef(HKEY_LOCAL_MACHINE)
        .open_subkey_with_flags(r"SOFTWARE\buaa\V6Only", KEY_QUERY_VALUE | KEY_WOW64_64KEY)
        .and_then(|key| key.get_value::<std::ffi::OsString, _>("RuntimeDirectory"))
        .map_err(|_| "后台组件路径缺失，请使用完整 MSI 修复安装。".to_owned())?;
    normalize_dir(Path::new(&dir))
}

fn normalize_dir(dir: &Path) -> Result<PathBuf, String> {
    if !dir.is_absolute() {
        return Err("后台组件路径无效，请使用完整 MSI 修复安装。".into());
    }
    // Windows PowerShell 5.1 cannot resolve Split-Path/Join-Path on \\?\C:\...
    Ok(dunce::simplified(dir).to_owned())
}

struct Handle(SC_HANDLE);

impl Drop for Handle {
    fn drop(&mut self) {
        // SAFETY: only successful OpenSCManagerW/OpenServiceW calls produce a Handle.
        unsafe { CloseServiceHandle(self.0) };
    }
}

// Check the SCM only after a pipe failure. A running or transitioning service
// may briefly have no pipe, and querying it must never require elevation.
fn query_status() -> io::Result<SERVICE_STATUS> {
    // SAFETY: null selects the local SCM. The service name is a static UTF-16
    // string, both handles stay alive for the query, and status is writable.
    unsafe {
        let manager = OpenSCManagerW(ptr::null(), ptr::null(), SC_MANAGER_CONNECT);
        if manager.is_null() {
            return Err(io::Error::last_os_error());
        }
        let manager = Handle(manager);
        let service = OpenServiceW(manager.0, w!("V6Only"), SERVICE_QUERY_STATUS);
        if service.is_null() {
            return Err(io::Error::last_os_error());
        }
        let service = Handle(service);
        let mut status = SERVICE_STATUS::default();
        if QueryServiceStatus(service.0, &mut status) == 0 {
            return Err(io::Error::last_os_error());
        }
        Ok(status)
    }
}

pub fn connection_error(error: io::Error) -> String {
    describe(query_status(), error)
}

fn describe(status: io::Result<SERVICE_STATUS>, error: io::Error) -> String {
    match status {
        Ok(s) if s.dwCurrentState == SERVICE_STOPPED => {
            let mut message =
                "SERVICE_STOPPED: 后台服务已停止，请点击「启动后台服务」。".to_owned();
            if s.dwWin32ExitCode != 0 {
                message.push_str(&format!(" Windows 退出码 {}", s.dwWin32ExitCode));
            }
            message
        }
        Err(e) if e.raw_os_error() == Some(ERROR_SERVICE_DOES_NOT_EXIST as i32) => {
            "SERVICE_MISSING: 后台服务尚未安装，请点击「安装并启用」。".into()
        }
        _ => format!("SERVICE_UNAVAILABLE: 后台服务暂时无法连接，请稍后重试。{error}"),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use windows_sys::Win32::System::Services::{
        SERVICE_PAUSED, SERVICE_RUNNING, SERVICE_START_PENDING, SERVICE_STOP_PENDING,
    };

    #[test]
    fn powershell_gets_an_ordinary_drive_path_for_the_bundled_script() {
        for dir in [r"\\?\D:\软件\V6 Only\windows", r"D:\软件\V6 Only\windows"] {
            assert_eq!(
                normalize_dir(Path::new(dir))
                    .unwrap()
                    .join("desktop-install.ps1"),
                Path::new(r"D:\软件\V6 Only\windows\desktop-install.ps1")
            );
        }
        assert!(normalize_dir(Path::new(r"windows")).is_err());
        assert!(normalize_dir(Path::new(r"C:windows")).is_err());
    }

    #[test]
    fn only_confirmed_stops_and_missing_services_offer_repair() {
        let message = |state| describe(state, io::ErrorKind::BrokenPipe.into());
        let status = |state, code| {
            Ok(SERVICE_STATUS {
                dwCurrentState: state,
                dwWin32ExitCode: code,
                ..Default::default()
            })
        };
        assert!(message(status(SERVICE_STOPPED, 0)).starts_with("SERVICE_STOPPED:"));
        assert!(message(status(SERVICE_STOPPED, 1067)).contains("1067"));
        let missing = io::Error::from_raw_os_error(ERROR_SERVICE_DOES_NOT_EXIST as i32);
        assert!(message(Err(missing)).starts_with("SERVICE_MISSING:"));
        for state in [
            SERVICE_RUNNING,
            SERVICE_START_PENDING,
            SERVICE_STOP_PENDING,
            SERVICE_PAUSED,
        ] {
            assert!(message(status(state, 0)).starts_with("SERVICE_UNAVAILABLE:"));
        }
        assert!(message(Err(io::ErrorKind::PermissionDenied.into()))
            .starts_with("SERVICE_UNAVAILABLE:"));
    }
}
