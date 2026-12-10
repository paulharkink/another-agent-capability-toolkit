package approvalprompt

import (
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	credUI                = windows.NewLazySystemDLL("credui.dll")
	user32                = windows.NewLazySystemDLL("user32.dll")
	secur32               = windows.NewLazySystemDLL("secur32.dll")
	advapi32              = windows.NewLazySystemDLL("advapi32.dll")
	ole32                 = windows.NewLazySystemDLL("ole32.dll")
	promptForCredentials  = credUI.NewProc("CredUIPromptForWindowsCredentialsW")
	getWindowStation      = user32.NewProc("GetProcessWindowStation")
	getUserObjectInfo     = user32.NewProc("GetUserObjectInformationW")
	connectUntrusted      = secur32.NewProc("LsaConnectUntrusted")
	deregisterLogon       = secur32.NewProc("LsaDeregisterLogonProcess")
	logonUser             = secur32.NewProc("LsaLogonUser")
	freeReturnBuffer      = secur32.NewProc("LsaFreeReturnBuffer")
	allocateLocallyUnique = advapi32.NewProc("AllocateLocallyUniqueId")
	coTaskMemFree         = ole32.NewProc("CoTaskMemFree")
)

const (
	enumerateCurrentUser = 0x200
	windowObjectFlags    = 1
	visibleWindowStation = 1
	interactiveLogon     = 2
)

type credentialUIInfo struct {
	size    uint32
	parent  uintptr
	message *uint16
	caption *uint16
	banner  uintptr
}

type lsaString struct {
	length        uint16
	maximumLength uint16
	buffer        *byte
}

type tokenSource struct {
	name [8]byte
	id   windows.LUID
}

type quotaLimits struct {
	pagedPool, nonpagedPool, minimumWorkingSet, maximumWorkingSet, pagefile uintptr
	timeLimit                                                               int64
}

func interactiveWindowsStation() bool {
	var session uint32
	if err := windows.ProcessIdToSessionId(uint32(os.Getpid()), &session); err != nil || session == 0 {
		return false
	}
	station, _, _ := getWindowStation.Call()
	if station == 0 {
		return false
	}
	var info struct {
		inherit, reserved, flags uint32
	}
	var size uint32
	ok, _, _ := getUserObjectInfo.Call(station, windowObjectFlags, uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info), uintptr(unsafe.Pointer(&size)))
	return ok != 0 && info.flags&visibleWindowStation != 0
}

func verifyWindowsUser(message string) int {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if !interactiveWindowsStation() || promptForCredentials.Find() != nil {
		return workerUnavailable
	}
	current, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || current.User.Sid == nil {
		return workerUnavailable
	}
	text, err := windows.UTF16PtrFromString(message)
	if err != nil {
		return workerUnavailable
	}
	info := credentialUIInfo{
		size:    uint32(unsafe.Sizeof(credentialUIInfo{})),
		message: text,
		caption: windows.StringToUTF16Ptr("AACT user verification"),
	}
	var authenticationPackage, credentialsSize uint32
	var credentials unsafe.Pointer
	result, _, _ := promptForCredentials.Call(
		uintptr(unsafe.Pointer(&info)), 0, uintptr(unsafe.Pointer(&authenticationPackage)),
		0, 0, uintptr(unsafe.Pointer(&credentials)), uintptr(unsafe.Pointer(&credentialsSize)),
		0, enumerateCurrentUser,
	)
	if credentials != nil {
		defer func() {
			clear(unsafe.Slice((*byte)(credentials), credentialsSize))
			coTaskMemFree.Call(uintptr(credentials))
		}()
	}
	if result == uintptr(windows.ERROR_CANCELLED) {
		return workerDenied
	}
	if result != 0 || credentials == nil || credentialsSize == 0 {
		return workerUnavailable
	}

	return verifyWindowsCredentials(credentials, credentialsSize, authenticationPackage, current.User.Sid)
}

func verifyWindowsCredentials(credentials unsafe.Pointer, length, authenticationPackage uint32, expected *windows.SID) int {
	var lsa windows.Handle
	status, _, _ := connectUntrusted.Call(uintptr(unsafe.Pointer(&lsa)))
	if status != 0 {
		return workerUnavailable
	}
	defer deregisterLogon.Call(uintptr(lsa))

	source := tokenSource{name: [8]byte{'A', 'A', 'C', 'T'}}
	if ok, _, _ := allocateLocallyUnique.Call(uintptr(unsafe.Pointer(&source.id))); ok == 0 {
		return workerUnavailable
	}
	originText := []byte("AACT\x00")
	origin := lsaString{length: 4, maximumLength: 5, buffer: &originText[0]}
	var profile unsafe.Pointer
	var profileLength, substatus uint32
	var logonID windows.LUID
	var token windows.Token
	var quota quotaLimits
	status, _, _ = logonUser.Call(uintptr(lsa), uintptr(unsafe.Pointer(&origin)), interactiveLogon,
		uintptr(authenticationPackage), uintptr(credentials), uintptr(length), 0,
		uintptr(unsafe.Pointer(&source)), uintptr(unsafe.Pointer(&profile)), uintptr(unsafe.Pointer(&profileLength)),
		uintptr(unsafe.Pointer(&logonID)), uintptr(unsafe.Pointer(&token)), uintptr(unsafe.Pointer(&quota)),
		uintptr(unsafe.Pointer(&substatus)))
	if profile != nil {
		defer freeReturnBuffer.Call(uintptr(profile))
	}
	if token != 0 {
		defer token.Close()
	}
	if uint32(status) != 0 || substatus != 0 || token == 0 {
		switch windows.NTStatus(status) {
		case windows.STATUS_LOGON_FAILURE, windows.STATUS_WRONG_PASSWORD, windows.STATUS_NO_SUCH_USER,
			windows.STATUS_ACCOUNT_RESTRICTION, windows.STATUS_PASSWORD_EXPIRED, windows.STATUS_ACCOUNT_DISABLED,
			windows.STATUS_ACCOUNT_LOCKED_OUT:
			return workerFailed
		default:
			return workerUnavailable
		}
	}
	authenticated, err := token.GetTokenUser()
	if err != nil || authenticated.User.Sid == nil {
		return workerUnavailable
	}
	if !expected.Equals(authenticated.User.Sid) {
		return workerFailed
	}
	return workerApproved
}
