package bgraph

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"slices"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/model"
)

const (
	snapshotMagic        = "BGS1"
	snapshotCodecVersion = 1
	snapshotHeaderLen    = 8
	snapshotTrailerLen   = 4
)

var (
	errSnapshotCorrupt = errors.New("corrupt analysis snapshot")
	errSnapshotVersion = errors.New("unsupported analysis snapshot version")
)

type analysisEncoder struct {
	intern map[string]uint32
	strs   []string
	strLen int
	body   []byte
}

func (e *analysisEncoder) str(s string) uint32 {
	if s == "" {
		return 0
	}
	if id, ok := e.intern[s]; ok {
		return id
	}
	id := uint32(len(e.strs) + 1)
	e.intern[s] = id
	e.strs = append(e.strs, s)
	e.strLen += len(s)
	return id
}

func (e *analysisEncoder) putUvarint(v uint64) {
	e.body = binary.AppendUvarint(e.body, v)
}

func (e *analysisEncoder) putVarint(v int64) {
	e.body = binary.AppendVarint(e.body, v)
}

func (e *analysisEncoder) putStr(s string) {
	e.putUvarint(uint64(e.str(s)))
}

func (e *analysisEncoder) putBool(v bool) {
	if v {
		e.body = append(e.body, 1)
	} else {
		e.body = append(e.body, 0)
	}
}

// putSliceLen distinguishes nil (0) from an empty non-nil slice (1) and length n (n+1),
// preserving exact structural equality across round-trips.
func (e *analysisEncoder) putSliceLen(isNil bool, n int) {
	if isNil {
		e.putUvarint(0)
		return
	}
	e.putUvarint(uint64(n) + 1)
}

func (e *analysisEncoder) putStrings(ss []string) {
	e.putSliceLen(ss == nil, len(ss))
	for _, s := range ss {
		e.putStr(s)
	}
}

// encodeAnalysis encodes a into the pure-Go interned binary snapshot format (BGS1) with trailing IEEE CRC32.
// Output is deterministic for a given *eco.Analysis (Roles are encoded in sorted key order).
func encodeAnalysis(a *eco.Analysis) []byte {
	if a == nil {
		a = &eco.Analysis{}
	}
	estStrs := len(a.Roles) + len(a.Projects)*2 + len(a.Tests)*2 + 16
	enc := analysisEncoder{
		intern: make(map[string]uint32, estStrs),
		strs:   make([]string, 0, estStrs),
		body:   make([]byte, 0, len(a.Roles)*4+len(a.Edges)*10+len(a.Tests)*16+64),
	}

	// Projects
	enc.putSliceLen(a.Projects == nil, len(a.Projects))
	for _, p := range a.Projects {
		enc.putStr(p.Eco)
		enc.putStr(p.Dir)
		enc.putStr(p.Name)
	}

	// Roles (sorted deterministically by key)
	enc.putUvarint(uint64(len(a.Roles)))
	if len(a.Roles) > 0 {
		keys := make([]string, 0, len(a.Roles))
		for k := range a.Roles {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			enc.putStr(k)
			enc.putStr(string(a.Roles[k]))
		}
	}

	// Edges
	enc.putSliceLen(a.Edges == nil, len(a.Edges))
	for _, ed := range a.Edges {
		enc.putStr(ed.From)
		enc.putStr(ed.To)
		enc.putStr(string(ed.Kind))
		enc.putVarint(int64(ed.Line))
		enc.putStr(ed.Spec)
		enc.putStr(string(ed.Provenance))
	}

	// Unresolved
	enc.putSliceLen(a.Unresolved == nil, len(a.Unresolved))
	for _, u := range a.Unresolved {
		enc.putStr(u.File)
		enc.putStr(u.Spec)
		enc.putStr(string(u.Class))
		enc.putVarint(int64(u.Line))
		enc.putStr(string(u.ScopeTier))
		enc.putStr(u.ScopeDir)
		enc.putStr(u.Detail)
		enc.putStrings(u.TriggerGlobs)
		enc.putBool(u.SkipTests)
	}

	// Tests
	enc.putSliceLen(a.Tests == nil, len(a.Tests))
	for _, u := range a.Tests {
		enc.putStr(u.Eco)
		enc.putStr(u.ID)
		enc.putStr(u.Project)
		enc.putStrings(u.Files)
		enc.putStr(u.Runner)
		enc.putBool(u.Whole)
		enc.putStr(u.Package)
		enc.putStr(u.Config)
		enc.putStr(u.BinDir)
		enc.putStrings(u.RunnerPaths)
		enc.putStrings(u.TestModules)
		enc.putStr(u.Dir)
	}

	// Warnings
	enc.putSliceLen(a.Warnings == nil, len(a.Warnings))
	for _, w := range a.Warnings {
		enc.putStr(string(w.Tier))
		enc.putStr(w.Reason)
		enc.putStr(w.Path)
		enc.putStr(w.Scope)
		enc.putStr(w.Detail)
		enc.putStr(w.Suggest)
		enc.putStr(w.Eco)
		enc.putBool(w.Exact)
		enc.putStrings(w.Seeds)
	}

	// Assemble header + string table + body + CRC32 trailer.
	capHint := snapshotHeaderLen + 16 + len(enc.strs)*2 + enc.strLen + len(enc.body) + snapshotTrailerLen
	out := make([]byte, 0, capHint)
	out = append(out, snapshotMagic[0], snapshotMagic[1], snapshotMagic[2], snapshotMagic[3], snapshotCodecVersion, 0, 0, 0)
	out = binary.AppendUvarint(out, uint64(len(enc.strs)))
	out = binary.AppendUvarint(out, uint64(enc.strLen))
	for _, s := range enc.strs {
		out = binary.AppendUvarint(out, uint64(len(s)))
	}
	for _, s := range enc.strs {
		out = append(out, s...)
	}
	out = append(out, enc.body...)
	crc := crc32.ChecksumIEEE(out)
	out = binary.LittleEndian.AppendUint32(out, crc)
	return out
}

type analysisDecoder struct {
	b     []byte
	pos   int
	table []string
}

func (d *analysisDecoder) rem() int { return len(d.b) - d.pos }

func (d *analysisDecoder) uvarint() (uint64, error) {
	v, n := binary.Uvarint(d.b[d.pos:])
	if n <= 0 {
		return 0, errSnapshotCorrupt
	}
	d.pos += n
	return v, nil
}

func (d *analysisDecoder) varint() (int64, error) {
	v, n := binary.Varint(d.b[d.pos:])
	if n <= 0 {
		return 0, errSnapshotCorrupt
	}
	d.pos += n
	return v, nil
}

func (d *analysisDecoder) str() (string, error) {
	idx, err := d.uvarint()
	if err != nil || idx >= uint64(len(d.table)) {
		return "", errSnapshotCorrupt
	}
	return d.table[idx], nil
}

func (d *analysisDecoder) boolVal() (bool, error) {
	if d.pos >= len(d.b) {
		return false, errSnapshotCorrupt
	}
	v := d.b[d.pos]
	d.pos++
	switch v {
	case 0:
		return false, nil
	case 1:
		return true, nil
	default:
		return false, errSnapshotCorrupt
	}
}

func (d *analysisDecoder) sliceLen(minElemBytes int) (isNil bool, n int, err error) {
	raw, err := d.uvarint()
	if err != nil {
		return false, 0, err
	}
	if raw == 0 {
		return true, 0, nil
	}
	count := raw - 1
	maxCount := uint64(d.rem())
	if minElemBytes > 1 {
		maxCount /= uint64(minElemBytes)
	}
	if count > maxCount {
		return false, 0, errSnapshotCorrupt
	}
	return false, int(count), nil
}

func (d *analysisDecoder) strings() ([]string, error) {
	isNil, n, err := d.sliceLen(1)
	if err != nil || isNil {
		return nil, err
	}
	out := make([]string, n)
	for i := range n {
		s, err := d.str()
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}

// decodeAnalysis decodes a BGS1 binary snapshot, verifying magic, version, CRC32, and all bounds.
// Any corruption, truncation, or trailing garbage returns a non-nil error without panicking or over-allocating.
func decodeAnalysis(data []byte) (*eco.Analysis, error) {
	if len(data) < snapshotHeaderLen+snapshotTrailerLen {
		return nil, errSnapshotCorrupt
	}
	if string(data[:4]) != snapshotMagic {
		return nil, errSnapshotCorrupt
	}
	if data[4] != snapshotCodecVersion {
		return nil, fmt.Errorf("%w: %d", errSnapshotVersion, data[4])
	}
	if data[5] != 0 || data[6] != 0 || data[7] != 0 {
		return nil, errSnapshotCorrupt
	}
	payloadEnd := len(data) - snapshotTrailerLen
	wantCRC := binary.LittleEndian.Uint32(data[payloadEnd:])
	if crc32.ChecksumIEEE(data[:payloadEnd]) != wantCRC {
		return nil, errSnapshotCorrupt
	}

	d := analysisDecoder{b: data[:payloadEnd], pos: snapshotHeaderLen}

	// Decode string intern table into a single string arena allocation.
	strCount, err := d.uvarint()
	if err != nil || strCount > uint64(d.rem()) {
		return nil, errSnapshotCorrupt
	}
	totalBytes, err := d.uvarint()
	if err != nil || totalBytes > uint64(d.rem()) {
		return nil, errSnapshotCorrupt
	}
	if strCount > uint64(d.rem()) {
		return nil, errSnapshotCorrupt
	}
	lengths := make([]int, int(strCount))
	var sum uint64
	for i := range lengths {
		l, err := d.uvarint()
		if err != nil || l > totalBytes-sum {
			return nil, errSnapshotCorrupt
		}
		lengths[i] = int(l)
		sum += l
	}
	if sum != totalBytes || totalBytes > uint64(d.rem()) {
		return nil, errSnapshotCorrupt
	}
	arena := string(d.b[d.pos : d.pos+int(totalBytes)])
	d.pos += int(totalBytes)
	d.table = make([]string, int(strCount)+1)
	off := 0
	for i, l := range lengths {
		d.table[i+1] = arena[off : off+l]
		off += l
	}

	out := &eco.Analysis{}

	// Projects (min 3 bytes per entry)
	if isNil, n, err := d.sliceLen(3); err != nil {
		return nil, err
	} else if !isNil {
		out.Projects = make([]eco.Project, n)
		for i := range n {
			e, err := d.str()
			if err != nil {
				return nil, err
			}
			dir, err := d.str()
			if err != nil {
				return nil, err
			}
			name, err := d.str()
			if err != nil {
				return nil, err
			}
			out.Projects[i] = eco.Project{Eco: e, Dir: dir, Name: name}
		}
	}

	// Roles (min 2 bytes per entry; always non-nil map)
	roleCount, err := d.uvarint()
	if err != nil || roleCount > uint64(d.rem())/2 {
		return nil, errSnapshotCorrupt
	}
	out.Roles = make(map[string]model.Role, int(roleCount))
	for range int(roleCount) {
		k, err := d.str()
		if err != nil {
			return nil, err
		}
		v, err := d.str()
		if err != nil {
			return nil, err
		}
		out.Roles[k] = model.Role(v)
	}

	// Edges (min 6 bytes per entry)
	if isNil, n, err := d.sliceLen(6); err != nil {
		return nil, err
	} else if !isNil {
		out.Edges = make([]model.Edge, n)
		for i := range n {
			from, err := d.str()
			if err != nil {
				return nil, err
			}
			to, err := d.str()
			if err != nil {
				return nil, err
			}
			kind, err := d.str()
			if err != nil {
				return nil, err
			}
			line, err := d.varint()
			if err != nil {
				return nil, err
			}
			spec, err := d.str()
			if err != nil {
				return nil, err
			}
			prov, err := d.str()
			if err != nil {
				return nil, err
			}
			out.Edges[i] = model.Edge{
				From:       from,
				To:         to,
				Kind:       model.EdgeKind(kind),
				Line:       int(line),
				Spec:       spec,
				Provenance: model.Provenance(prov),
			}
		}
	}

	// Unresolved (min 9 bytes per entry)
	if isNil, n, err := d.sliceLen(9); err != nil {
		return nil, err
	} else if !isNil {
		out.Unresolved = make([]model.Unresolved, n)
		for i := range n {
			file, err := d.str()
			if err != nil {
				return nil, err
			}
			spec, err := d.str()
			if err != nil {
				return nil, err
			}
			class, err := d.str()
			if err != nil {
				return nil, err
			}
			line, err := d.varint()
			if err != nil {
				return nil, err
			}
			tier, err := d.str()
			if err != nil {
				return nil, err
			}
			scopeDir, err := d.str()
			if err != nil {
				return nil, err
			}
			detail, err := d.str()
			if err != nil {
				return nil, err
			}
			globs, err := d.strings()
			if err != nil {
				return nil, err
			}
			skipTests, err := d.boolVal()
			if err != nil {
				return nil, err
			}
			out.Unresolved[i] = model.Unresolved{
				File:         file,
				Spec:         spec,
				Class:        model.UnresolvedClass(class),
				Line:         int(line),
				ScopeTier:    model.Tier(tier),
				ScopeDir:     scopeDir,
				Detail:       detail,
				TriggerGlobs: globs,
				SkipTests:    skipTests,
			}
		}
	}

	// Tests (min 12 bytes per entry)
	if isNil, n, err := d.sliceLen(12); err != nil {
		return nil, err
	} else if !isNil {
		out.Tests = make([]model.TestUnit, n)
		for i := range n {
			e, err := d.str()
			if err != nil {
				return nil, err
			}
			id, err := d.str()
			if err != nil {
				return nil, err
			}
			proj, err := d.str()
			if err != nil {
				return nil, err
			}
			files, err := d.strings()
			if err != nil {
				return nil, err
			}
			runner, err := d.str()
			if err != nil {
				return nil, err
			}
			whole, err := d.boolVal()
			if err != nil {
				return nil, err
			}
			pkg, err := d.str()
			if err != nil {
				return nil, err
			}
			cfg, err := d.str()
			if err != nil {
				return nil, err
			}
			binDir, err := d.str()
			if err != nil {
				return nil, err
			}
			rpaths, err := d.strings()
			if err != nil {
				return nil, err
			}
			tmods, err := d.strings()
			if err != nil {
				return nil, err
			}
			dir, err := d.str()
			if err != nil {
				return nil, err
			}
			out.Tests[i] = model.TestUnit{
				Eco:         e,
				ID:          id,
				Project:     proj,
				Files:       files,
				Runner:      runner,
				Whole:       whole,
				Package:     pkg,
				Config:      cfg,
				BinDir:      binDir,
				RunnerPaths: rpaths,
				TestModules: tmods,
				Dir:         dir,
			}
		}
	}

	// Warnings (min 9 bytes per entry)
	if isNil, n, err := d.sliceLen(9); err != nil {
		return nil, err
	} else if !isNil {
		out.Warnings = make([]model.Widening, n)
		for i := range n {
			tier, err := d.str()
			if err != nil {
				return nil, err
			}
			reason, err := d.str()
			if err != nil {
				return nil, err
			}
			p, err := d.str()
			if err != nil {
				return nil, err
			}
			scope, err := d.str()
			if err != nil {
				return nil, err
			}
			detail, err := d.str()
			if err != nil {
				return nil, err
			}
			suggest, err := d.str()
			if err != nil {
				return nil, err
			}
			e, err := d.str()
			if err != nil {
				return nil, err
			}
			exact, err := d.boolVal()
			if err != nil {
				return nil, err
			}
			seeds, err := d.strings()
			if err != nil {
				return nil, err
			}
			out.Warnings[i] = model.Widening{
				Tier:    model.Tier(tier),
				Reason:  reason,
				Path:    p,
				Scope:   scope,
				Detail:  detail,
				Suggest: suggest,
				Eco:     e,
				Exact:   exact,
				Seeds:   seeds,
			}
		}
	}

	if d.pos != len(d.b) {
		return nil, errSnapshotCorrupt
	}
	return out, nil
}
