package host

import "time"

// LASTINPUTINFO.dwTime is a DWORD tick count that wraps after 49.7 days; uint32 subtraction survives the wrap:
// https://learn.microsoft.com/en-us/windows/win32/api/sysinfoapi/nf-sysinfoapi-gettickcount
func inputIdleSince(nowTicks uint64, lastInputTicks uint32) time.Duration {
	return time.Duration(uint32(nowTicks)-lastInputTicks) * time.Millisecond
}
