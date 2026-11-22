//go:build windows

package winfont

import (
	"encoding/binary"
	"fmt"

	"golang.org/x/sys/windows"
)

// LogonSessionID identifies the current logon session (the
// AuthenticationId LUID from the process token). Fonts added with
// AddFontResourceEx live until the session ends, so two runs with the
// same ID share one font table. Returns "" if it cannot be read.
func LogonSessionID() string {
	tok := windows.GetCurrentProcessToken()
	// TOKEN_STATISTICS: TokenId LUID (8 bytes), AuthenticationId LUID
	// (8 bytes), then fields this does not need. 56 bytes on all arches.
	var buf [56]byte
	var n uint32
	if err := windows.GetTokenInformation(tok, windows.TokenStatistics, &buf[0], uint32(len(buf)), &n); err != nil || n < 16 {
		return ""
	}
	low := binary.LittleEndian.Uint32(buf[8:12])
	high := int32(binary.LittleEndian.Uint32(buf[12:16]))
	return fmt.Sprintf("%d:%d", high, low)
}
