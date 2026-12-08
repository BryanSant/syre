//go:build windows

package worker

import (
	"context"
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseTCPListenerTable(t *testing.T) {
	name := func(pid uint32) string { return map[uint32]string{42: "syre", 7: "node"}[pid] }

	// Two IPv4 rows: 0.0.0.0:8420 (pid 42) and 127.0.0.1:135 (privileged, left out).
	v4 := make([]byte, 4+2*tcpRow4Size)
	binary.LittleEndian.PutUint32(v4, 2)
	row := v4[4:]
	binary.LittleEndian.PutUint32(row[0:], 2)                    // MIB_TCP_STATE_LISTEN
	binary.LittleEndian.PutUint32(row[8:], uint32(0x20|0xE4<<8)) // 8420 = 0x20E4, network order
	binary.LittleEndian.PutUint32(row[20:], 42)
	row = v4[4+tcpRow4Size:]
	copy(row[4:8], []byte{127, 0, 0, 1})
	binary.LittleEndian.PutUint32(row[8:], uint32(0x00|0x87<<8)) // 135
	binary.LittleEndian.PutUint32(row[20:], 7)
	got := parseTCPListenerTable(v4, false, name)
	if len(got) != 1 || got[0].Port != 8420 || got[0].Process != "syre" || got[0].Address != "0.0.0.0" {
		t.Fatalf("v4 = %+v, want one 0.0.0.0:8420 syre", got)
	}

	// One IPv6 row: [::1]:5173 (pid 7).
	v6 := make([]byte, 4+tcpRow6Size)
	binary.LittleEndian.PutUint32(v6, 1)
	row = v6[4:]
	row[15] = 1
	binary.LittleEndian.PutUint32(row[20:], uint32(0x14|0x35<<8)) // 5173 = 0x1435
	binary.LittleEndian.PutUint32(row[52:], 7)
	got = parseTCPListenerTable(v6, true, name)
	if len(got) != 1 || got[0].Port != 5173 || got[0].Process != "node" || got[0].Address != "::1" {
		t.Fatalf("v6 = %+v, want one [::1]:5173 node", got)
	}

	// A count larger than the buffer stops at the end; a short buffer is empty.
	binary.LittleEndian.PutUint32(v6, 9)
	if got := parseTCPListenerTable(v6, true, name); len(got) != 1 {
		t.Fatalf("truncated table = %+v, want the one whole row", got)
	}
	if got := parseTCPListenerTable([]byte{1}, false, name); got != nil {
		t.Fatalf("short buffer = %+v, want nil", got)
	}
}

func TestCollectListeningPortsFindsOwnListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	exe, _ := os.Executable()
	want := strings.TrimSuffix(filepath.Base(exe), filepath.Ext(exe))
	// The platform list, before CollectListeningPorts keeps the lowest maxPorts: a busy
	// machine (a full test run's hubs) has more listeners than that, and an ephemeral
	// port sorts last.
	for _, p := range collectPlatformPorts(context.Background()) {
		if p.Port == port {
			if p.Process != want || p.Address != "127.0.0.1" {
				t.Fatalf("port %d = %+v, want process %q on 127.0.0.1", port, p, want)
			}
			return
		}
	}
	t.Fatalf("listening port %d not listed", port)
}
