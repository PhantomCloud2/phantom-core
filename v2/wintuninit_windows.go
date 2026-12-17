//go:build windows

package v2

import (
	"runtime"
	"time"
	"unsafe"

	pb "internal-libcore/corerpc"

	tun "github.com/sagernet/sing-tun"
	"golang.org/x/sys/windows"
)

const winTunEnumerator = "SWD\\Wintun"

var guidDevClassNet = windows.GUID{
	Data1: 0x4d36e972,
	Data2: 0xe325,
	Data3: 0x11ce,
	Data4: [8]byte{0xbf, 0xc1, 0x08, 0x00, 0x2b, 0xe1, 0x03, 0x18},
}

func init() {
	tun.TunnelType = "internal"
}

// cleanupStaleWinTunAdapters force-removes phantom or broken "internal Tunnel"
// devnodes left behind by crashes or failed starts.
//
// It is called before StartService (to clear leftover devnodes that would block
// WintunCreateAdapter while OpenAdapter returns not found) and on failure paths
// (StopAndAlert, failed Stop, failed ServiceReload) with flushGC=true so Go GC
// finalizers run WintunCloseAdapter first. It must NOT be called on the normal
// Stop path because WintunCloseAdapter already removes the adapter synchronously.
func cleanupStaleWinTunAdapters(flushGC bool) {
	expectedDesc := winTunExpectedDesc(tun.TunnelType)
	if expectedDesc == "" {
		return
	}

	if flushGC {
		if !hasMatchingWinTunDevice(winTunEnumerator, expectedDesc) {
			return
		}
		// sing-tun leaks the Wintun adapter handle if StartSession fails;
		// trigger GC finalizers so closeAdapter executes WintunCloseAdapter first.
		runtime.GC()
		time.Sleep(50 * time.Millisecond)
		runtime.GC()
		time.Sleep(50 * time.Millisecond)
	}

	devInfo, err := windows.SetupDiGetClassDevsEx(&guidDevClassNet, winTunEnumerator, 0, 0, 0, "")
	if err != nil {
		return
	}
	defer devInfo.Close()

	for i := 0; ; i++ {
		devInfoData, err := devInfo.EnumDeviceInfo(i)
		if err != nil {
			break
		}

		desc, friendly, ok := matchWinTunDevInfo(devInfo, devInfoData, expectedDesc)
		if !ok {
			continue
		}

		var status, problem uint32
		cmErr := windows.CM_Get_DevNode_Status(&status, &problem, devInfoData.DevInst, 0)
		present := cmErr == nil
		hasProblem := cmErr == nil && (status&windows.DN_HAS_PROBLEM != 0)

		if !shouldRemoveStaleWinTun(expectedDesc, desc, friendly, present, hasProblem) {
			continue
		}

		removeParams := windows.RemoveDeviceParams{
			ClassInstallHeader: *windows.MakeClassInstallHeader(windows.DIF_REMOVE),
			Scope:              windows.DI_REMOVEDEVICE_GLOBAL,
		}
		if err := devInfo.SetClassInstallParams(devInfoData, &removeParams.ClassInstallHeader, uint32(unsafe.Sizeof(removeParams))); err == nil {
			if err := devInfo.CallClassInstaller(windows.DIF_REMOVE, devInfoData); err == nil {
				Log(pb.LogLevel_DEBUG, pb.LogType_CORE, "removed stale wintun adapter: "+winTunEnumerator)
			}
		}
	}
}

func hasMatchingWinTunDevice(enumerator, expectedDesc string) bool {
	devInfo, err := windows.SetupDiGetClassDevsEx(&guidDevClassNet, enumerator, 0, 0, 0, "")
	if err != nil {
		return false
	}
	defer devInfo.Close()

	for i := 0; ; i++ {
		devInfoData, err := devInfo.EnumDeviceInfo(i)
		if err != nil {
			return false
		}
		if _, _, ok := matchWinTunDevInfo(devInfo, devInfoData, expectedDesc); ok {
			return true
		}
	}
}

func matchWinTunDevInfo(devInfo windows.DevInfo, devInfoData *windows.DevInfoData, expectedDesc string) (string, string, bool) {
	desc := readWinDeviceRegString(devInfo, devInfoData, windows.SPDRP_DEVICEDESC)
	friendly := readWinDeviceRegString(devInfo, devInfoData, windows.SPDRP_FRIENDLYNAME)
	ok := matchesWinTunDesc(desc, expectedDesc) || matchesWinTunDesc(friendly, expectedDesc)
	return desc, friendly, ok
}

func readWinDeviceRegString(devInfo windows.DevInfo, devInfoData *windows.DevInfoData, prop windows.SPDRP) string {
	val, err := devInfo.DeviceRegistryProperty(devInfoData, prop)
	if err != nil {
		return ""
	}
	s, _ := val.(string)
	return s
}
