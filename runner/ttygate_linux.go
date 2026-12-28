//go:build linux && (amd64 || arm64)

package runner

// The tty gate: a cgroup v2 device program (BPF_PROG_TYPE_CGROUP_DEVICE) on the
// environment's cgroup, next to crun's own. The kernel runs every attached
// device program on each open of a device node and allows the open only if all
// of them allow it, so crun's rule ("c 166:* rwm", any ttyACM) and this
// program's (only the numbers its boards have now) together allow exactly the
// current numbers. Unlike the device nodes, the gate also covers handles the
// environment kept: an O_PATH fd or a hard link to a removed node still
// re-opens as its number, and the gate refuses that number once it is closed.
//
// The program looks numbers up in a hash map the daemon updates in place:
//   key major<<20 | 0xFFFFF  present: this major is followed (else: allowed,
//                            crun's rules decide)
//   key major<<20 | minor    value 1: open; absent or 0: refused

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"runtime"
	"syscall"
	"unsafe"
)

const (
	bpfMapCreate      = 0
	bpfMapUpdateElem  = 2
	bpfProgLoad       = 5
	bpfProgAttach     = 8
	bpfProgDetach     = 9
	bpfProgGetFDByID  = 13
	bpfMapGetFDByID   = 14
	bpfObjGetInfoByFD = 15
	bpfProgQuery      = 16

	bpfMapTypeHash         = 1
	bpfProgTypeCgroupDev   = 15
	bpfCgroupDevice        = 6 // attach type
	bpfFAllowMulti         = 2
	ttyGateName            = "hitl_tty"
	ttyGateMajorSentinel   = 0xFFFFF
	ttyGateMaxEntries      = 512
	bpfDevcgDevChar        = 2
	bpfPseudoMapFD         = 1
	bpfFuncMapLookupElem   = 1
	ttyGateVerifierLogSize = 1 << 16
)

func ttyGateKey(major, minor int) uint32 { return uint32(major)<<20 | uint32(minor)&0xFFFFF }

// eBPF instruction encoding.
func insn(code uint8, dst, src uint8, off int16, imm int32) []byte {
	b := make([]byte, 8)
	b[0] = code
	b[1] = src<<4 | dst
	binary.LittleEndian.PutUint16(b[2:], uint16(off))
	binary.LittleEndian.PutUint32(b[4:], uint32(imm))
	return b
}

// ttyGateProg is the gate program for the map with fd mapFD.
func ttyGateProg(mapFD int) []byte {
	const (
		ldxW   = 0x61 // r_dst = *(u32 *)(r_src + off)
		stxW   = 0x63 // *(u32 *)(r_dst + off) = r_src
		movK   = 0xb7
		movX   = 0xbf
		andK   = 0x57
		orK    = 0x47
		orX    = 0x4f
		addK   = 0x07
		lshK   = 0x67
		jeqK   = 0x15
		jneK   = 0x55
		ja     = 0x05
		ldImm  = 0x18
		call   = 0x85
		exit   = 0x95
		r0, r1 = 0, 1
		r2, r6 = 2, 6
		r7     = 7
		r10    = 10
	)
	var p [][]byte
	add := func(i ...[]byte) { p = append(p, i...) }
	lookup := func() { // r0 = map[*(u32 *)(r10-4)]
		add(insn(ldImm, r1, bpfPseudoMapFD, 0, int32(mapFD)), insn(0, 0, 0, 0, 0))
		add(insn(movX, r2, r10, 0, 0), insn(addK, r2, 0, 0, -4), insn(call, 0, 0, 0, bpfFuncMapLookupElem))
	}
	add(insn(movX, r6, r1, 0, 0))               // 0  r6 = ctx
	add(insn(ldxW, r2, r6, 0, 0))               // 1  access_type
	add(insn(andK, r2, 0, 0, 0xffff))           // 2  device type
	add(insn(jneK, r2, 0, 25, bpfDevcgDevChar)) // 3  not a char device -> ALLOW (29)
	add(insn(ldxW, r7, r6, 4, 0))               // 4  major
	add(insn(lshK, r7, 0, 0, 20))               // 5
	add(insn(movX, r2, r7, 0, 0))               // 6
	add(insn(orK, r2, 0, 0, ttyGateMajorSentinel))
	add(insn(stxW, r10, r2, -4, 0)) // 8
	lookup()                        // 9-13
	add(insn(jeqK, r0, 0, 14, 0))   // 14 major not followed -> ALLOW (29)
	add(insn(ldxW, r2, r6, 8, 0))   // 15 minor
	add(insn(orX, r2, r7, 0, 0))    // 16
	add(insn(stxW, r10, r2, -4, 0)) // 17
	lookup()                        // 18-22
	add(insn(jeqK, r0, 0, 3, 0))    // 23 no entry -> DENY (27)
	add(insn(ldxW, r1, r0, 0, 0))   // 24 value
	add(insn(jeqK, r1, 0, 1, 0))    // 25 0 -> DENY (27)
	add(insn(ja, 0, 0, 2, 0))       // 26 -> ALLOW (29)
	add(insn(movK, r0, 0, 0, 0))    // 27 DENY
	add(insn(exit, 0, 0, 0, 0))     // 28
	add(insn(movK, r0, 0, 0, 1))    // 29 ALLOW
	add(insn(exit, 0, 0, 0, 0))     // 30
	return bytes.Join(p, nil)
}

func bpfCall(cmd int, attr []byte) (int, error) {
	r, _, e := syscall.Syscall(sysBPF, uintptr(cmd), uintptr(unsafe.Pointer(&attr[0])), uintptr(len(attr)))
	runtime.KeepAlive(attr)
	if e != 0 {
		return -1, e
	}
	return int(r), nil
}

func ptr(b []byte) uint64 { return uint64(uintptr(unsafe.Pointer(&b[0]))) }

type bpfGate struct{ mapFD, progFD int }

// openBPFGate attaches a fresh gate in state st to cgroup dir cg, then detaches
// every gate an earlier daemon attached there. The new gate's map is filled
// before it is attached (an empty map would allow everything), and the old gates
// go only once it is in place, so there is no moment without a gate.
func openBPFGate(cg string, st gateState) (*bpfGate, error) {
	cgfd, err := syscall.Open(cg, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer syscall.Close(cgfd)
	old, err := queryGates(cgfd)
	if err != nil {
		return nil, fmt.Errorf("query device programs: %w", err)
	}
	defer func() {
		for _, o := range old {
			o.close()
		}
	}()
	g, err := newBPFGate()
	if err != nil {
		return nil, err
	}
	for _, m := range st.majors {
		if err := g.followMajor(m); err != nil {
			g.close()
			return nil, err
		}
	}
	for _, n := range st.open {
		if err := g.allow(n[0], n[1]); err != nil {
			g.close()
			return nil, err
		}
	}
	a := make([]byte, 20)
	binary.LittleEndian.PutUint32(a[0:], uint32(cgfd))
	binary.LittleEndian.PutUint32(a[4:], uint32(g.progFD))
	binary.LittleEndian.PutUint32(a[8:], bpfCgroupDevice)
	binary.LittleEndian.PutUint32(a[12:], bpfFAllowMulti)
	if _, err := bpfCall(bpfProgAttach, a); err != nil {
		g.close()
		return nil, fmt.Errorf("attach: %w", err)
	}
	// An old gate only ever narrows what the new one allows (all must allow), so
	// detaching it now leaves exactly the new state.
	for _, o := range old {
		binary.LittleEndian.PutUint32(a[4:], uint32(o.progFD))
		binary.LittleEndian.PutUint32(a[12:], 0)
		if _, err := bpfCall(bpfProgDetach, a); err != nil {
			log.Printf("podman: tty gate: detach an earlier gate on %s: %v (it stays, stricter)", cg, err)
		}
	}
	return g, nil
}

func newBPFGate() (*bpfGate, error) {
	m := make([]byte, 48)
	binary.LittleEndian.PutUint32(m[0:], bpfMapTypeHash)
	binary.LittleEndian.PutUint32(m[4:], 4)
	binary.LittleEndian.PutUint32(m[8:], 4)
	binary.LittleEndian.PutUint32(m[12:], ttyGateMaxEntries)
	copy(m[28:44], ttyGateName)
	mapFD, err := bpfCall(bpfMapCreate, m)
	if err != nil {
		return nil, fmt.Errorf("map create: %w", err)
	}
	prog := ttyGateProg(mapFD)
	lic := []byte("Dual MIT/GPL\x00")
	logBuf := make([]byte, ttyGateVerifierLogSize)
	a := make([]byte, 128)
	binary.LittleEndian.PutUint32(a[0:], bpfProgTypeCgroupDev)
	binary.LittleEndian.PutUint32(a[4:], uint32(len(prog)/8))
	binary.LittleEndian.PutUint64(a[8:], ptr(prog))
	binary.LittleEndian.PutUint64(a[16:], ptr(lic))
	binary.LittleEndian.PutUint32(a[24:], 1)
	binary.LittleEndian.PutUint32(a[28:], uint32(len(logBuf)))
	binary.LittleEndian.PutUint64(a[32:], ptr(logBuf))
	copy(a[48:64], ttyGateName)
	progFD, err := bpfCall(bpfProgLoad, a)
	runtime.KeepAlive(prog)
	runtime.KeepAlive(lic)
	runtime.KeepAlive(logBuf)
	if err != nil {
		syscall.Close(mapFD)
		v := string(bytes.TrimRight(logBuf, "\x00"))
		if len(v) > 400 {
			v = v[len(v)-400:]
		}
		return nil, fmt.Errorf("load: %w (verifier: %s)", err, v)
	}
	return &bpfGate{mapFD: mapFD, progFD: progFD}, nil
}

// queryGates returns the tty gates attached to cgroup cgfd (by program name),
// each with its map.
func queryGates(cgfd int) ([]*bpfGate, error) {
	ids := make([]byte, 4*64)
	a := make([]byte, 40)
	binary.LittleEndian.PutUint32(a[0:], uint32(cgfd))
	binary.LittleEndian.PutUint32(a[4:], bpfCgroupDevice)
	binary.LittleEndian.PutUint64(a[16:], ptr(ids))
	binary.LittleEndian.PutUint32(a[24:], 64)
	if _, err := bpfCall(bpfProgQuery, a); err != nil {
		return nil, err
	}
	n := int(binary.LittleEndian.Uint32(a[24:]))
	var out []*bpfGate
	for i := 0; i < n && i < 64; i++ {
		id := binary.LittleEndian.Uint32(ids[4*i:])
		b := make([]byte, 16)
		binary.LittleEndian.PutUint32(b[0:], id)
		pfd, err := bpfCall(bpfProgGetFDByID, b)
		if err != nil {
			continue
		}
		mapIDs := make([]byte, 4*4)
		info := make([]byte, 256)
		binary.LittleEndian.PutUint32(info[52:], 4)
		binary.LittleEndian.PutUint64(info[56:], ptr(mapIDs))
		g := make([]byte, 16)
		binary.LittleEndian.PutUint32(g[0:], uint32(pfd))
		binary.LittleEndian.PutUint32(g[4:], uint32(len(info)))
		binary.LittleEndian.PutUint64(g[8:], ptr(info))
		_, err = bpfCall(bpfObjGetInfoByFD, g)
		runtime.KeepAlive(info)
		runtime.KeepAlive(mapIDs)
		name := string(bytes.TrimRight(info[64:80], "\x00"))
		if err != nil || name != ttyGateName || binary.LittleEndian.Uint32(info[52:]) < 1 {
			syscall.Close(pfd)
			continue
		}
		mb := make([]byte, 16)
		copy(mb, mapIDs[:4])
		mfd, err := bpfCall(bpfMapGetFDByID, mb)
		if err != nil {
			syscall.Close(pfd)
			continue
		}
		out = append(out, &bpfGate{mapFD: mfd, progFD: pfd})
	}
	return out, nil
}

func (g *bpfGate) put(key, val uint32) error {
	k := make([]byte, 4)
	v := make([]byte, 4)
	binary.LittleEndian.PutUint32(k, key)
	binary.LittleEndian.PutUint32(v, val)
	a := make([]byte, 32)
	binary.LittleEndian.PutUint32(a[0:], uint32(g.mapFD))
	binary.LittleEndian.PutUint64(a[8:], ptr(k))
	binary.LittleEndian.PutUint64(a[16:], ptr(v))
	_, err := bpfCall(bpfMapUpdateElem, a)
	runtime.KeepAlive(k)
	runtime.KeepAlive(v)
	return err
}

func (g *bpfGate) followMajor(major int) error {
	if major <= 0 {
		return errors.New("no tty major")
	}
	return g.put(ttyGateKey(major, ttyGateMajorSentinel), 1)
}
func (g *bpfGate) allow(major, minor int) error { return g.put(ttyGateKey(major, minor), 1) }
func (g *bpfGate) deny(major, minor int) error  { return g.put(ttyGateKey(major, minor), 0) }
func (g *bpfGate) close() {
	syscall.Close(g.mapFD)
	syscall.Close(g.progFD)
}
