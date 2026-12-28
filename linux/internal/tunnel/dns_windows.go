package tunnel

import (
	"errors"
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"wayveil/linux/internal/winnet"
)

// This local NRPT entry belongs exclusively to Wayveil. Domain policy is never modified.
const tunnelNRPTKey = `SYSTEM\CurrentControlSet\Services\Dnscache\Parameters\DnsPolicyConfig\{b0be7e15-0c39-48c0-b236-d983a7bfd952}`

var (
	setInterfaceDNS = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("SetInterfaceDnsSettings")
	flushDNSCache   = windows.NewLazySystemDLL("dnsapi.dll").NewProc("DnsFlushResolverCache")
)

// DNS_INTERFACE_SETTINGS version 1 from netioapi.h.
type interfaceDNSSettings struct {
	Version             uint32
	Flags               uint64
	Domain              *uint16
	NameServer          *uint16
	SearchList          *uint16
	RegistrationEnabled uint32
	RegisterAdapterName uint32
	EnableLLMNR         uint32
	QueryAdapterName    uint32
	ProfileNameServer   *uint16
}

func setAdapterDNS(guid windows.GUID, server string) error {
	if runtime.GOARCH != "amd64" {
		return errors.New("Windows tunnel DNS requires amd64.")
	}
	if err := setInterfaceDNS.Find(); err != nil {
		return fmt.Errorf("Set adapter DNS requires Windows 10 2004 or later: %w", err)
	}
	settings := interfaceDNSSettings{
		Version: 1,
		// DNS_SETTING_NAMESERVER | DNS_SETTING_SEARCHLIST | DNS_SETTING_DOMAIN.
		Flags:      0x0002 | 0x0004 | 0x0020,
		NameServer: windows.StringToUTF16Ptr(server),
		SearchList: windows.StringToUTF16Ptr(""),
		Domain:     windows.StringToUTF16Ptr(""),
	}
	// Windows amd64 passes the 16-byte GUID argument by reference.
	result, _, _ := setInterfaceDNS.Call(uintptr(unsafe.Pointer(&guid)), uintptr(unsafe.Pointer(&settings)))
	if result != 0 {
		return fmt.Errorf("Set Wayveil adapter DNS: %w", windows.Errno(result))
	}
	return nil
}

func applyTunnelDNS(guid windows.GUID) error {
	if err := setAdapterDNS(guid, "172.19.0.2"); err != nil {
		return err
	}
	key, _, err := registry.CreateKey(registry.LOCAL_MACHINE, tunnelNRPTKey, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("Create Wayveil NRPT rule: %w", err)
	}
	// These match Add-DnsClientNrptRule -Namespace . -NameServers 172.19.0.2.
	err = errors.Join(
		key.SetStringsValue("Name", []string{"."}),
		key.SetStringValue("GenericDNSServers", "172.19.0.2"),
		key.SetDWordValue("ConfigOptions", 8),
		key.SetDWordValue("Version", 2),
		key.SetStringValue("IPSECCARestriction", ""),
		key.Close(),
	)
	if err != nil {
		return fmt.Errorf("Write Wayveil NRPT rule: %w", err)
	}
	return refreshDNSPolicy()
}

func restoreTunnelDNS() error {
	var failures []error
	if err := registry.DeleteKey(registry.LOCAL_MACHINE, tunnelNRPTKey); err != nil && !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		failures = append(failures, fmt.Errorf("Remove Wayveil NRPT rule: %w", err))
	}
	// Refresh even if the key is gone: a previous cleanup may have failed to notify Dnscache.
	// A stopped or starting Dnscache reads the updated policy when it starts.
	if err := refreshDNSPolicy(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_CANNOT_ACCEPT_CTRL) && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
		failures = append(failures, err)
	}
	adapter, err := winnet.WayveilInterface()
	if err != nil {
		failures = append(failures, err)
	} else if adapter != nil {
		if err := setAdapterDNS(adapter.InterfaceGuid, ""); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func refreshDNSPolicy() error {
	manager, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return fmt.Errorf("Open service manager for DNS policy refresh: %w", err)
	}
	defer windows.CloseServiceHandle(manager)
	service, err := windows.OpenService(manager, windows.StringToUTF16Ptr("Dnscache"), windows.SERVICE_PAUSE_CONTINUE)
	if err != nil {
		return fmt.Errorf("Open Dnscache for DNS policy refresh: %w", err)
	}
	defer windows.CloseServiceHandle(service)
	var status windows.SERVICE_STATUS
	err = windows.ControlService(service, windows.SERVICE_CONTROL_PARAMCHANGE, &status)
	if err != nil {
		return fmt.Errorf("Reload DNS policy: %w", err)
	}
	result, _, err := flushDNSCache.Call()
	if result == 0 {
		return fmt.Errorf("Flush DNS resolver cache: %w", err)
	}
	return nil
}
