//go:build windows

package v2

import (
	"errors"
	"runtime"
	"strings"
	"time"
	"unsafe"

	pb "internal-libcore/corerpc"

	tun "github.com/sagernet/sing-tun"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var guidDevClassNet = windows.GUID{
	Data1: 0x4d36e972,
	Data2: 0xe325,
	Data3: 0x11ce,
	Data4: [8]byte{0xbf, 0xc1, 0x08, 0x00, 0x2b, 0xe1, 0x03, 0x18},
}

type winAdapterStatus struct {
	luid       uint64
	operStatus uint32
}

func init() {
	tun.TunnelType = "internal"
}

func cleanupStaleWinTunAdapters(flushGC bool) {
	expectedDesc := winTunExpectedDesc(tun.TunnelType)
	if expectedDesc == "" {
		return
	}

	enumerator := "SWD\\Wintun"
	if major, _, _ := windows.RtlGetNtVersionNumbers(); major < 10 {
		enumerator = "ROOT\\Wintun"
	}

	if flushGC {
		if !hasMatchingWinTunDevice(enumerator, expectedDesc) {
			return
		}
		// sing-tun leaks the Wintun adapter handle if StartSession fails;
		// trigger GC finalizers so closeAdapter executes WintunCloseAdapter first.
		runtime.GC()
		time.Sleep(50 * time.Millisecond)
		runtime.GC()
		time.Sleep(50 * time.Millisecond)
	}

	devInfo, err := windows.SetupDiGetClassDevsEx(&guidDevClassNet, enumerator, 0, 0, 0, "")
	if err != nil {
		return
	}
	defer devInfo.Close()

	var (
		byLUID       map[uint64]winAdapterStatus
		byGUID       map[string]winAdapterStatus
		hasTable     bool
		queriedTable bool
	)
	for i := 0; ; i++ {
		devInfoData, err := devInfo.EnumDeviceInfo(i)
		if err != nil {
			break
		}

		desc, friendly, ok := matchWinTunDevInfo(devInfo, devInfoData, expectedDesc)
		if !ok {
			continue
		}

		if !queriedTable {
			byLUID, byGUID, hasTable = queryWindowsAdapterStatuses()
			queriedTable = true
		}

		netCfgID, devLUID := readWinDeviceDriverInfo(devInfo, devInfoData)
		var status, problem uint32
		cmErr := windows.CM_Get_DevNode_Status(&status, &problem, devInfoData.DevInst, 0)
		present := cmErr == nil
		hasProblem := cmErr == nil && (status&windows.DN_HAS_PROBLEM != 0)

		var (
			adapter winAdapterStatus
			found   bool
		)
		if hasTable {
			if devLUID != 0 {
				adapter, found = byLUID[devLUID]
			}
			if !found && netCfgID != "" {
				adapter, found = byGUID[netCfgID]
			}
		}

		if !shouldRemoveStaleWinTun(expectedDesc, desc, friendly, present, hasProblem, hasTable, found, adapter.operStatus) {
			continue
		}

		removeParams := windows.RemoveDeviceParams{
			ClassInstallHeader: *windows.MakeClassInstallHeader(windows.DIF_REMOVE),
			Scope:              windows.DI_REMOVEDEVICE_GLOBAL,
		}
		if err := devInfo.SetClassInstallParams(devInfoData, &removeParams.ClassInstallHeader, uint32(unsafe.Sizeof(removeParams))); err == nil {
			if err := devInfo.CallClassInstaller(windows.DIF_REMOVE, devInfoData); err == nil {
				Log(pb.LogLevel_DEBUG, pb.LogType_CORE, "removed stale wintun adapter: "+enumerator)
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

func queryWindowsAdapterStatuses() (map[uint64]winAdapterStatus, map[string]winAdapterStatus, bool) {
	const flags = windows.GAA_FLAG_SKIP_UNICAST |
		windows.GAA_FLAG_SKIP_ANYCAST |
		windows.GAA_FLAG_SKIP_MULTICAST |
		windows.GAA_FLAG_SKIP_DNS_SERVER |
		windows.GAA_FLAG_INCLUDE_ALL_INTERFACES

	size := uint32(15 * 1024)
	var buf []byte
	var err error
	for range 4 {
		buf = make([]byte, size)
		err = windows.GetAdaptersAddresses(
			windows.AF_UNSPEC,
			flags,
			0,
			(*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])),
			&size,
		)
		if err == nil {
			break
		}
		if !errors.Is(err, windows.ERROR_BUFFER_OVERFLOW) || size == 0 {
			return nil, nil, false
		}
	}
	if err != nil {
		return nil, nil, false
	}

	byLUID := make(map[uint64]winAdapterStatus)
	byGUID := make(map[string]winAdapterStatus)
	for aa := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])); aa != nil; aa = aa.Next {
		status := winAdapterStatus{luid: aa.Luid, operStatus: aa.OperStatus}
		if aa.Luid != 0 {
			byLUID[aa.Luid] = status
		}
		if aa.AdapterName != nil {
			if guid := strings.ToUpper(strings.TrimSpace(windows.BytePtrToString(aa.AdapterName))); guid != "" {
				byGUID[guid] = status
			}
		}
	}
	return byLUID, byGUID, true
}

func readWinDeviceRegString(devInfo windows.DevInfo, devInfoData *windows.DevInfoData, prop windows.SPDRP) string {
	val, err := devInfo.DeviceRegistryProperty(devInfoData, prop)
	if err != nil {
		return ""
	}
	s, _ := val.(string)
	return s
}

func readWinDeviceDriverInfo(devInfo windows.DevInfo, devInfoData *windows.DevInfoData) (string, uint64) {
	handle, err := devInfo.OpenDevRegKey(devInfoData, windows.DICS_FLAG_GLOBAL, 0, windows.DIREG_DRV, windows.KEY_QUERY_VALUE)
	if err != nil {
		return "", 0
	}
	key := registry.Key(handle)
	defer key.Close()

	var netCfgID string
	if rawID, _, err := key.GetStringValue("NetCfgInstanceId"); err == nil {
		netCfgID = strings.ToUpper(strings.TrimSpace(rawID))
	}
	luidIndex, _, errIdx := key.GetIntegerValue("NetLuidIndex")
	ifType, _, errType := key.GetIntegerValue("*IfType")
	if errIdx == nil && errType == nil {
		return netCfgID, composeWinNetLUID(uint32(ifType), uint32(luidIndex))
	}
	return netCfgID, 0
}
