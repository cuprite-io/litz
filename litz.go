//go:build amd64 || arm64 || mips64le || ppc64le || riscv64 || loong64

package litz

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"
)

// Version is the current version of the Litz serialization library.
const Version = "v0.9.1"

// FormatVersion is the current SBC-IPR wire format version written into
// payload headers (byte 4). Format v2 embeds a per-struct layout
// fingerprint in header bytes 5-7, validated by strict unmarshalers.
// Lenient unmarshalers additionally accept format v1 headers.
const FormatVersion = 2

// HIBI Type Constants
const (
	TypeNull uint8 = iota
	TypeInt
	TypeFloat
	TypeBool
	TypeString
	TypeBytes
	TypeMap
	TypeSlice
	TypeUint
)

// Sentinel Errors to avoid heap allocations on error paths
var (
	ErrBufferTooShort     = errors.New("litz.Unmarshal: buffer too short for fixed part")
	ErrUnalignedBuffer    = errors.New("litz.Unmarshal: input buffer is not 8-byte aligned")
	ErrNilDestination     = errors.New("litz.Unmarshal: destination is nil")
	ErrNilSource          = errors.New("litz.Marshal: source is nil")
	ErrStringOutOfBounds  = errors.New("litz.Unmarshal: string out of bounds")
	ErrSliceOutOfBounds   = errors.New("litz.Unmarshal: slice out of bounds")
	ErrPointerOutOfBounds = errors.New("litz.Unmarshal: nested pointer out of bounds")
	ErrSizeOverflow       = errors.New("litz.Marshal: size integer overflow")
	ErrInvalidHeader      = errors.New("litz.Unmarshal: invalid format signature or version")
	ErrInvalidHIBIType    = errors.New("litz.Dynamic: invalid type for this operation")
	ErrMaxDepthExceeded   = errors.New("litz: maximum recursion depth exceeded")
	ErrNotDeepCopyable    = errors.New("litz: value cannot be deep-copied")
)

// DefaultMaxDepth is the default maximum recursion depth allowed during
// serialization, deserialization, cloning, and dynamic interface conversion
// to prevent stack exhaustion from cyclic or maliciously crafted payloads.
const DefaultMaxDepth = 64

// AlignedBuffer allocates an 8-byte aligned byte slice. Go's runtime allocator
// aligns heap allocations to 8-byte boundaries automatically for sizes >= 8 bytes.
// For size == 0, an empty non-nil slice is returned. If size < 0 or size exceeds
// integer or runtime allocation limits, nil is returned instead of panicking.
func AlignedBuffer(size int) (buf []byte) {
	defer func() {
		if recover() != nil {
			buf = nil
		}
	}()
	if size < 0 || uint64(size) > uint64(math.MaxInt)-7 {
		return nil
	}
	if size == 0 {
		return []byte{}
	}
	u64Slice := make([]uint64, (size+7)/8)
	return unsafe.Slice((*byte)(unsafe.Pointer(&u64Slice[0])), len(u64Slice)*8)[:size]
}

// CloneAligned copies an arbitrary (potentially unaligned) byte slice into a freshly
// allocated 8-byte aligned buffer suitable for zero-copy Litz unmarshaling.
// If buf is empty or nil, it returns nil.
func CloneAligned(buf []byte) []byte {
	if len(buf) == 0 {
		return nil
	}
	aligned := AlignedBuffer(len(buf))
	copy(aligned, buf)
	return aligned
}

// EnsureAligned returns buf unchanged if its backing memory is already 8-byte aligned,
// or returns an 8-byte aligned copy (via CloneAligned) if it is unaligned.
// If buf is empty or nil, it returns nil.
func EnsureAligned(buf []byte) []byte {
	if len(buf) == 0 {
		return nil
	}
	if uintptr(unsafe.Pointer(unsafe.SliceData(buf)))%8 == 0 {
		return buf
	}
	return CloneAligned(buf)
}

// DefaultPoolMaxCap is the default maximum buffer capacity (16 MiB) retained in a Pool.
// Buffers larger than this capacity are released to the garbage collector upon Put
// to prevent memory bloat during massive payload spikes.
const DefaultPoolMaxCap = 16 * 1024 * 1024

// Pool is a wrapper around sync.Pool for reusing 8-byte aligned serialization buffers.
type Pool struct {
	pool        sync.Pool
	initialSize int
	maxCap      int
	zeroOnPut   bool
}

// NewPool creates a buffer pool with the specified initial buffer size and DefaultPoolMaxCap.
func NewPool(initialSize int) *Pool {
	return NewPoolWithMaxCap(initialSize, DefaultPoolMaxCap)
}

// NewPoolWithMaxCap creates a buffer pool with a custom initial size and maximum retention capacity.
func NewPoolWithMaxCap(initialSize, maxCap int) *Pool {
	if initialSize <= 0 {
		initialSize = 2048
	}
	if maxCap <= 0 {
		maxCap = DefaultPoolMaxCap
	}
	p := &Pool{
		initialSize: initialSize,
		maxCap:      maxCap,
	}
	p.pool = sync.Pool{
		New: func() any {
			buf := AlignedBuffer(p.initialSize)
			return &buf
		},
	}
	return p
}

// SetZeroOnPut enables or disables zeroing out buffer memory upon Put.
// This is an opt-in security setting for multi-tenant or sensitive pipelines.
func (p *Pool) SetZeroOnPut(enable bool) {
	if p == nil {
		return
	}
	p.zeroOnPut = enable
}

// Get returns a pointer to an 8-byte aligned buffer with length minSize.
// If minSize is negative or overflows integer allocation limits, Get returns nil.
func (p *Pool) Get(minSize int) *[]byte {
	if p == nil {
		return nil
	}
	if minSize < 0 || uint64(minSize) > uint64(math.MaxInt)-7 {
		return nil
	}
	pooled, ok := p.pool.Get().(*[]byte)
	var bufPtr *[]byte
	if ok && pooled != nil {
		bufPtr = pooled
	} else {
		// Zero-value Pool (no New func) or unexpected pooled value: allocate fresh.
		fresh := AlignedBuffer(p.initialSize)
		if fresh == nil {
			return nil
		}
		bufPtr = &fresh
	}
	if cap(*bufPtr) < minSize {
		newSize := minSize
		if minSize < 1024*1024 && minSize <= math.MaxInt/2 { // Up to 1MB, double size
			newSize = minSize * 2
		}
		newBuf := AlignedBuffer(newSize)
		if newBuf == nil {
			return nil
		}
		res := newBuf[:minSize]
		return &res
	}
	*bufPtr = (*bufPtr)[:minSize]
	return bufPtr
}

// Put returns a buffer back to the pool.
// To prevent pool contamination and memory bloat:
//   - Buffers with capacity smaller than initialSize are discarded.
//   - Buffers with capacity exceeding maxCap are discarded.
//   - Unaligned buffers are safely discarded to ensure recycled buffers maintain strict 8-byte alignment.
// If SetZeroOnPut is enabled, the buffer capacity is zeroed via clear() before recycling.
func (p *Pool) Put(bufPtr *[]byte) {
	if p == nil || bufPtr == nil || cap(*bufPtr) < p.initialSize || cap(*bufPtr) > p.maxCap {
		return
	}
	if cap(*bufPtr) > 0 && uintptr(unsafe.Pointer(unsafe.SliceData(*bufPtr)))%8 != 0 {
		return
	}
	if p.zeroOnPut {
		clear((*bufPtr)[:cap(*bufPtr)])
	}
	p.pool.Put(bufPtr)
}

// HashKey computes FNV-1a 32-bit hash for a string key.
func HashKey(key string) uint32 {
	var hash uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		hash ^= uint32(key[i])
		hash *= 16777619
	}
	return hash
}

// Dynamic represents unstructured schema-less data backed by raw bytes.
// It implements the Hash-Indexed Binary Index (HIBI) protocol.
type Dynamic struct {
	buf     []byte
	valType uint8
}

// NewDynamic creates a new Dynamic reader wrapping the given HIBI buffer and type code.
func NewDynamic(buf []byte, valType uint8) *Dynamic {
	return &Dynamic{buf: buf, valType: valType}
}

func (d *Dynamic) IsNil() bool {
	if d == nil || d.valType == TypeNull {
		return true
	}
	switch d.valType {
	case TypeString:
		return false
	case TypeBytes:
		return d.buf == nil
	case TypeInt, TypeUint, TypeFloat:
		return len(d.buf) < 8
	case TypeBool:
		return len(d.buf) < 1
	case TypeMap:
		return len(d.buf) < 4
	case TypeSlice:
		return len(d.buf) < 8
	default:
		return len(d.buf) == 0
	}
}

func (d *Dynamic) Raw() []byte {
	if d == nil || d.valType == TypeNull {
		return nil
	}
	return d.buf
}

func (d *Dynamic) Type() uint8 {
	if d == nil {
		return TypeNull
	}
	return d.valType
}

func (d *Dynamic) Len() int {
	if d.IsNil() {
		return 0
	}
	if d.valType == TypeMap || d.valType == TypeSlice {
		if len(d.buf) < 4 {
			return 0
		}
		return int(*(*uint32)(unsafe.Pointer(&d.buf[0])))
	}
	return len(d.buf)
}

// Keys returns all keys present in the HIBI map
func (d *Dynamic) Keys() []string {
	if d.IsNil() || d.valType != TypeMap || len(d.buf) < 4 {
		return nil
	}
	numEntries := int(*(*uint32)(unsafe.Pointer(&d.buf[0])))
	if numEntries == 0 {
		return []string{}
	}
	maxEntries := (len(d.buf) - 4) / 16
	if numEntries > maxEntries {
		return nil
	}
	indexSize := 4 + numEntries*16
	keys := make([]string, numEntries)
	for i := 0; i < numEntries; i++ {
		entryOffset := 4 + i*16
		if entryOffset+16 > len(d.buf) {
			return nil
		}
		entryPtr := unsafe.Pointer(&d.buf[entryOffset])
		valOffset := *(*uint32)(unsafe.Add(entryPtr, 4))
		keyLen := *(*uint8)(unsafe.Add(entryPtr, 13))
		if valOffset < uint32(keyLen) {
			return nil
		}
		keyStart := int(valOffset - uint32(keyLen))
		if keyStart < indexSize || keyStart >= len(d.buf) || int(valOffset) > len(d.buf) {
			return nil
		}
		keys[i] = unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(&d.buf[0]), keyStart)), int(keyLen))
	}
	return keys
}

// Get performs an O(log N) binary search lookup for a key inside a HIBI map.
// Crucially, it resolves hash collisions by verifying the full key string.
func (d *Dynamic) Get(key string) *Dynamic {
	val, ok := d.GetView(key)
	if !ok {
		return nil
	}
	return &val
}

// GetView is like Get, but returns the value directly instead of a pointer.
// The returned Dynamic is a small value that aliases the parent buffer, so it
// performs no heap allocation and is the preferred lookup API on hot paths.
func (d *Dynamic) GetView(key string) (Dynamic, bool) {
	return d.getView(key)
}

// GetOK is like Get, but also returns a boolean indicating whether the key was found.
func (d *Dynamic) GetOK(key string) (*Dynamic, bool) {
	val, ok := d.getView(key)
	if !ok {
		return nil, false
	}
	return &val, true
}

func (d *Dynamic) getView(key string) (Dynamic, bool) {
	if d.IsNil() || d.valType != TypeMap || len(d.buf) < 4 {
		return Dynamic{}, false
	}
	numEntries := *(*uint32)(unsafe.Pointer(&d.buf[0]))
	if numEntries == 0 || numEntries > math.MaxInt32 {
		return Dynamic{}, false
	}
	maxEntries := (len(d.buf) - 4) / 16
	if int(numEntries) > maxEntries {
		return Dynamic{}, false
	}
	indexSize := 4 + int(numEntries)*16
	hash := HashKey(key)

	// Binary search on the index table which starts at offset 4.
	// Each entry is 16 bytes: Hash (4B), ValOffset (4B), ValLength (4B), ValType (1B), KeyLength (1B), Padding (2B).
	low := 0
	high := int(numEntries) - 1
	for low <= high {
		mid := (low + high) >> 1
		entryOffset := 4 + mid*16
		if entryOffset+16 > len(d.buf) {
			return Dynamic{}, false
		}
		entryPtr := unsafe.Pointer(&d.buf[entryOffset])
		entryHash := *(*uint32)(entryPtr)

		if entryHash == hash {
			// Read metadata
			valOffset := *(*uint32)(unsafe.Add(entryPtr, 4))
			valLength := *(*uint32)(unsafe.Add(entryPtr, 8))
			valType := *(*uint8)(unsafe.Add(entryPtr, 12))
			keyLen := *(*uint8)(unsafe.Add(entryPtr, 13))

			if valOffset >= uint32(keyLen) {
				keyStart := int(valOffset - uint32(keyLen))
				valStart := int(valOffset)
				valEnd := valStart + int(valLength)
				if keyStart >= indexSize && keyStart < len(d.buf) && valEnd <= len(d.buf) && valStart <= valEnd {
					// Verify if key matches (Hash collision verification)
					entryKey := unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(&d.buf[0]), keyStart)), int(keyLen))
					if entryKey == key {
						return Dynamic{
							buf:     d.buf[valStart:valEnd],
							valType: valType,
						}, true
					}
				}
			}

			// In case of a hash collision, keys with duplicate hashes are sorted adjacent
			// Scan left for same hash keys
			for l := mid - 1; l >= 0; l-- {
				lOffset := 4 + l*16
				lPtr := unsafe.Pointer(&d.buf[lOffset])
				if *(*uint32)(lPtr) != hash {
					break
				}
				lValOffset := *(*uint32)(unsafe.Add(lPtr, 4))
				lValLength := *(*uint32)(unsafe.Add(lPtr, 8))
				lValType := *(*uint8)(unsafe.Add(lPtr, 12))
				lKeyLen := *(*uint8)(unsafe.Add(lPtr, 13))
				if lValOffset < uint32(lKeyLen) {
					continue
				}
				lKeyStart := int(lValOffset - uint32(lKeyLen))
				lValStart := int(lValOffset)
				lValEnd := lValStart + int(lValLength)
				if lKeyStart >= indexSize && lKeyStart < len(d.buf) && lValEnd <= len(d.buf) && lValStart <= lValEnd {
					lKey := unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(&d.buf[0]), lKeyStart)), int(lKeyLen))
					if lKey == key {
						return Dynamic{
							buf:     d.buf[lValStart:lValEnd],
							valType: lValType,
						}, true
					}
				}
			}
			// Scan right for same hash keys
			for r := mid + 1; r < int(numEntries); r++ {
				rOffset := 4 + r*16
				if rOffset+16 > len(d.buf) {
					break
				}
				rPtr := unsafe.Pointer(&d.buf[rOffset])
				if *(*uint32)(rPtr) != hash {
					break
				}
				rValOffset := *(*uint32)(unsafe.Add(rPtr, 4))
				rValLength := *(*uint32)(unsafe.Add(rPtr, 8))
				rValType := *(*uint8)(unsafe.Add(rPtr, 12))
				rKeyLen := *(*uint8)(unsafe.Add(rPtr, 13))
				if rValOffset < uint32(rKeyLen) {
					continue
				}
				rKeyStart := int(rValOffset - uint32(rKeyLen))
				rValStart := int(rValOffset)
				rValEnd := rValStart + int(rValLength)
				if rKeyStart >= indexSize && rKeyStart < len(d.buf) && rValEnd <= len(d.buf) && rValStart <= rValEnd {
					rKey := unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(&d.buf[0]), rKeyStart)), int(rKeyLen))
					if rKey == key {
						return Dynamic{
							buf:     d.buf[rValStart:rValEnd],
							valType: rValType,
						}, true
					}
				}
			}
			return Dynamic{}, false
		} else if entryHash < hash {
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	return Dynamic{}, false
}

// Int returns the value as an int64.
func (d *Dynamic) Int() int64 {
	if d.IsNil() || d.valType != TypeInt || len(d.buf) < 8 {
		return 0
	}
	return *(*int64)(unsafe.Pointer(&d.buf[0]))
}

// Uint returns the value as a uint64.
func (d *Dynamic) Uint() uint64 {
	if d.IsNil() || d.valType != TypeUint || len(d.buf) < 8 {
		return 0
	}
	return *(*uint64)(unsafe.Pointer(&d.buf[0]))
}

// Float returns the value as a float64.
func (d *Dynamic) Float() float64 {
	if d.IsNil() || d.valType != TypeFloat || len(d.buf) < 8 {
		return 0.0
	}
	return *(*float64)(unsafe.Pointer(&d.buf[0]))
}

// Bool returns the value as a bool.
func (d *Dynamic) Bool() bool {
	if d.IsNil() || d.valType != TypeBool || len(d.buf) < 1 {
		return false
	}
	return d.buf[0] != 0
}

// String returns the value as a string (zero-copy pointer casting).
func (d *Dynamic) String() string {
	if d == nil || d.valType != TypeString || len(d.buf) == 0 {
		return ""
	}
	return unsafe.String(&d.buf[0], len(d.buf))
}

// Bytes returns the underlying byte slice.
func (d *Dynamic) Bytes() []byte {
	if d == nil || d.valType != TypeBytes || d.buf == nil {
		return nil
	}
	return d.buf
}

// Map converts the HIBI payload into a standard Go map[string]*Dynamic.
// Validates that this Dynamic object is actually a Map.
func (d *Dynamic) Map(keys []string) map[string]*Dynamic {
	if d.IsNil() || d.valType != TypeMap {
		return nil
	}
	m := make(map[string]*Dynamic, len(keys))
	for _, key := range keys {
		if val := d.Get(key); val != nil {
			m[key] = val
		}
	}
	return m
}

// Slice returns the dynamic elements if this Dynamic object is a slice.
// Validates that this Dynamic object is actually a Slice and resolves
// the dynamic element type from the slice header.
func (d *Dynamic) Slice() []*Dynamic {
	if d.IsNil() || d.valType != TypeSlice || len(d.buf) < 8 {
		return nil
	}
	numElements := *(*uint32)(unsafe.Pointer(&d.buf[0]))
	if numElements > math.MaxInt32 {
		return nil
	}
	if numElements == 0 {
		return []*Dynamic{}
	}
	maxElements := (len(d.buf) - 8) / 8
	if int(numElements) > maxElements {
		return nil
	}
	// Read the element type from offset 4 (as written by marshalSlice)
	eltType := d.buf[4]
	indexSize := 8 + int(numElements)*8

	slice := make([]*Dynamic, numElements)
	for i := 0; i < int(numElements); i++ {
		entryOffset := 8 + i*8 // index table starts after 8-byte slice header
		if entryOffset+8 > len(d.buf) {
			return nil
		}
		entryPtr := unsafe.Pointer(&d.buf[entryOffset])
		offset := *(*uint32)(entryPtr)
		length := *(*uint32)(unsafe.Add(entryPtr, 4))

		valStart := int(offset)
		valEnd := valStart + int(length)
		if valEnd > len(d.buf) || valStart > valEnd || valStart < indexSize {
			return nil
		}
		slice[i] = &Dynamic{buf: d.buf[valStart:valEnd], valType: eltType}
	}
	return slice
}

// visitKey uniquely identifies an object during deep copy to safely detect
// and reconstruct cycles while avoiding false collisions.
type visitKey struct {
	ptr  uintptr
	rtyp reflect.Type
	len  int
}

// Clone creates a deep copy of Go values (primitives, strings, slices, maps, *Dynamic,
// pointers, and structs supporting a Clone method) while safely tracking recursion depth and
// object cycles to prevent stack exhaustion. For generated Litz structs, callers should prefer
// calling the generated Clone() method directly on static types to avoid reflection overhead.
//
// If an unsupported or non-copyable type is encountered (such as channels, functions,
// unsafe pointers, or structs with unexported fields lacking a Clone method),
// ErrNotDeepCopyable is returned.
// If recursion exceeds DefaultMaxDepth, ErrMaxDepthExceeded is returned.
func Clone(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	return cloneWithDepthAndVisited(v, 0, nil)
}

// CloneAny performs a deep copy of common interface{} types to prevent use-after-free.
// It returns a deep copy of v, or nil if cloning fails or an unsupported type is encountered.
// Note that any failure is reported as nil, indistinguishable from cloning a nil value;
// prefer Clone when that distinction matters.
func CloneAny(v any) any {
	cloned, _ := Clone(v)
	return cloned
}

var errType = reflect.TypeOf((*error)(nil)).Elem()

func cloneSliceCopy[T any](s []T) []T {
	if s == nil {
		return nil
	}
	res := make([]T, len(s))
	copy(res, s)
	return res
}

func cloneDynamicValue(buf []byte, valType uint8) Dynamic {
	if buf == nil {
		return Dynamic{buf: nil, valType: valType}
	}
	b := make([]byte, len(buf))
	copy(b, buf)
	return Dynamic{buf: b, valType: valType}
}

func ensureVisited(visited map[visitKey]any) map[visitKey]any {
	if visited == nil {
		return make(map[visitKey]any)
	}
	return visited
}

func tryCustomClone(rv reflect.Value) (any, bool, error) {
	m := rv.MethodByName("Clone")
	if !m.IsValid() || m.Type().NumIn() != 0 {
		return nil, false, nil
	}
	numOut := m.Type().NumOut()
	if numOut == 1 {
		return m.Call(nil)[0].Interface(), true, nil
	}
	if numOut == 2 && m.Type().Out(1).Implements(errType) {
		results := m.Call(nil)
		if !results[1].IsNil() {
			return nil, true, results[1].Interface().(error)
		}
		return results[0].Interface(), true, nil
	}
	return nil, false, nil
}

func resolveClonedValue(cloned any, targetType reflect.Type) (reflect.Value, error) {
	if cloned == nil {
		switch targetType.Kind() {
		case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map:
			return reflect.Zero(targetType), nil
		default:
			return reflect.Value{}, ErrNotDeepCopyable
		}
	}
	val := reflect.ValueOf(cloned)
	if val.Type().AssignableTo(targetType) {
		return val, nil
	}
	if val.Type().ConvertibleTo(targetType) {
		return val.Convert(targetType), nil
	}
	return reflect.Value{}, ErrNotDeepCopyable
}

func cloneStructFields(src, dst reflect.Value, structType reflect.Type, depth int, visited map[visitKey]any) error {
	for i := 0; i < structType.NumField(); i++ {
		if !structType.Field(i).IsExported() {
			return ErrNotDeepCopyable
		}
	}
	for i := 0; i < structType.NumField(); i++ {
		clonedField, err := cloneWithDepthAndVisited(src.Field(i).Interface(), depth+1, visited)
		if err != nil {
			return err
		}
		resolved, err := resolveClonedValue(clonedField, structType.Field(i).Type)
		if err != nil {
			return err
		}
		dst.Field(i).Set(resolved)
	}
	return nil
}

func cloneWithDepthAndVisited(v any, depth int, visited map[visitKey]any) (any, error) {
	if depth > DefaultMaxDepth {
		return nil, ErrMaxDepthExceeded
	}
	if v == nil {
		return nil, nil
	}

	switch val := v.(type) {
	case int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, uintptr,
		float32, float64,
		complex64, complex128,
		bool:
		return val, nil

	case string:
		return strings.Clone(val), nil

	case []byte:
		return cloneSliceCopy(val), nil

	case *Dynamic:
		if val == nil {
			return (*Dynamic)(nil), nil
		}
		cloned := cloneDynamicValue(val.buf, val.valType)
		return &cloned, nil

	case Dynamic:
		return cloneDynamicValue(val.buf, val.valType), nil

	case time.Time:
		return val, nil

	case *time.Time:
		if val == nil {
			return (*time.Time)(nil), nil
		}
		tCopy := *val
		return &tCopy, nil

	case []string:
		if val == nil {
			return ([]string)(nil), nil
		}
		res := make([]string, len(val))
		for i := range val {
			res[i] = strings.Clone(val[i])
		}
		return res, nil

	case []int:
		return cloneSliceCopy(val), nil
	case []int8:
		return cloneSliceCopy(val), nil
	case []int16:
		return cloneSliceCopy(val), nil
	case []int32:
		return cloneSliceCopy(val), nil
	case []int64:
		return cloneSliceCopy(val), nil
	case []uint:
		return cloneSliceCopy(val), nil
	case []uint16:
		return cloneSliceCopy(val), nil
	case []uint32:
		return cloneSliceCopy(val), nil
	case []uint64:
		return cloneSliceCopy(val), nil
	case []float32:
		return cloneSliceCopy(val), nil
	case []float64:
		return cloneSliceCopy(val), nil
	case []bool:
		return cloneSliceCopy(val), nil

	case []any:
		if val == nil {
			return ([]any)(nil), nil
		}
		if len(val) == 0 {
			return []any{}, nil
		}
		rv := reflect.ValueOf(val)
		visited = ensureVisited(visited)
		key := visitKey{ptr: rv.Pointer(), rtyp: rv.Type(), len: len(val)}
		if existing, ok := visited[key]; ok {
			return existing, nil
		}
		res := make([]any, len(val))
		visited[key] = res
		for i := range val {
			clonedItem, err := cloneWithDepthAndVisited(val[i], depth+1, visited)
			if err != nil {
				return nil, err
			}
			res[i] = clonedItem
		}
		return res, nil

	case map[string]any:
		if val == nil {
			return (map[string]any)(nil), nil
		}
		if len(val) == 0 {
			return make(map[string]any), nil
		}
		rv := reflect.ValueOf(val)
		visited = ensureVisited(visited)
		key := visitKey{ptr: rv.Pointer(), rtyp: rv.Type(), len: 0}
		if existing, ok := visited[key]; ok {
			return existing, nil
		}
		m := make(map[string]any, len(val))
		visited[key] = m
		for k, valItem := range val {
			clonedItem, err := cloneWithDepthAndVisited(valItem, depth+1, visited)
			if err != nil {
				return nil, err
			}
			m[k] = clonedItem
		}
		return m, nil

	case map[string]string:
		if val == nil {
			return (map[string]string)(nil), nil
		}
		m := make(map[string]string, len(val))
		for k, vStr := range val {
			m[k] = strings.Clone(vStr)
		}
		return m, nil

	case map[string][]byte:
		if val == nil {
			return (map[string][]byte)(nil), nil
		}
		m := make(map[string][]byte, len(val))
		for k, b := range val {
			m[k] = cloneSliceCopy(b)
		}
		return m, nil

	default:
		return cloneReflect(v, depth, visited)
	}
}

func cloneReflect(v any, depth int, visited map[visitKey]any) (any, error) {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64,
		reflect.Complex64, reflect.Complex128:
		return v, nil

	case reflect.String:
		strClone := strings.Clone(rv.String())
		return reflect.ValueOf(strClone).Convert(rv.Type()).Interface(), nil

	case reflect.Pointer:
		return cloneReflectPointer(rv, depth, visited)

	case reflect.Struct:
		if cloned, ok, err := tryCustomClone(rv); ok {
			return cloned, err
		}
		if rv.NumField() > 1 {
			visited = ensureVisited(visited)
		}
		newStruct := reflect.New(rv.Type()).Elem()
		if err := cloneStructFields(rv, newStruct, rv.Type(), depth, visited); err != nil {
			return nil, err
		}
		return newStruct.Interface(), nil

	case reflect.Slice:
		return cloneReflectSlice(rv, depth, visited)

	case reflect.Map:
		return cloneReflectMap(rv, depth, visited)

	case reflect.Array:
		elemType := rv.Type().Elem()
		if rv.Len() > 1 {
			visited = ensureVisited(visited)
		}
		resArr := reflect.New(rv.Type()).Elem()
		for i := 0; i < rv.Len(); i++ {
			clonedElem, err := cloneWithDepthAndVisited(rv.Index(i).Interface(), depth+1, visited)
			if err != nil {
				return nil, err
			}
			resolved, err := resolveClonedValue(clonedElem, elemType)
			if err != nil {
				return nil, err
			}
			resArr.Index(i).Set(resolved)
		}
		return resArr.Interface(), nil

	case reflect.Interface:
		if rv.IsNil() {
			return nil, nil
		}
		return cloneWithDepthAndVisited(rv.Elem().Interface(), depth+1, visited)

	default:
		return nil, ErrNotDeepCopyable
	}
}

func cloneReflectPointer(rv reflect.Value, depth int, visited map[visitKey]any) (any, error) {
	if rv.IsNil() {
		return reflect.Zero(rv.Type()).Interface(), nil
	}
	elem := rv.Elem()
	elemType := elem.Type()

	// Check visited before custom Clone so aliased pointers resolve to the same copy.
	var key visitKey
	if elemType.Size() > 0 {
		visited = ensureVisited(visited)
		key = visitKey{ptr: rv.Pointer(), rtyp: rv.Type(), len: 0}
		if existing, ok := visited[key]; ok {
			return existing, nil
		}
	}

	if cloned, ok, err := tryCustomClone(rv); ok {
		if err == nil && elemType.Size() > 0 {
			visited[key] = cloned
		}
		return cloned, err
	}

	newPtr := reflect.New(elemType)
	if elemType.Size() == 0 {
		return newPtr.Interface(), nil
	}
	visited[key] = newPtr.Interface()

	switch elem.Kind() {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64,
		reflect.Complex64, reflect.Complex128:
		newPtr.Elem().Set(elem)
		return newPtr.Interface(), nil

	case reflect.String:
		strClone := strings.Clone(elem.String())
		newPtr.Elem().Set(reflect.ValueOf(strClone).Convert(elemType))
		return newPtr.Interface(), nil

	case reflect.Struct:
		if err := cloneStructFields(elem, newPtr.Elem(), elemType, depth, visited); err != nil {
			return nil, err
		}
		return newPtr.Interface(), nil

	default:
		clonedInner, err := cloneWithDepthAndVisited(elem.Interface(), depth+1, visited)
		if err != nil {
			return nil, err
		}
		resolved, err := resolveClonedValue(clonedInner, elemType)
		if err != nil {
			return nil, err
		}
		newPtr.Elem().Set(resolved)
		return newPtr.Interface(), nil
	}
}

func cloneReflectSlice(rv reflect.Value, depth int, visited map[visitKey]any) (any, error) {
	if rv.IsNil() {
		return reflect.Zero(rv.Type()).Interface(), nil
	}
	if rv.Len() == 0 {
		return reflect.MakeSlice(rv.Type(), 0, 0).Interface(), nil
	}
	elemType := rv.Type().Elem()
	if elemType.Size() == 0 {
		return reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len()).Interface(), nil
	}

	visited = ensureVisited(visited)
	key := visitKey{ptr: rv.Pointer(), rtyp: rv.Type(), len: rv.Len()}
	if existing, ok := visited[key]; ok {
		return existing, nil
	}
	resSlice := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
	visited[key] = resSlice.Interface()
	for i := 0; i < rv.Len(); i++ {
		clonedElem, err := cloneWithDepthAndVisited(rv.Index(i).Interface(), depth+1, visited)
		if err != nil {
			return nil, err
		}
		resolved, err := resolveClonedValue(clonedElem, elemType)
		if err != nil {
			return nil, err
		}
		resSlice.Index(i).Set(resolved)
	}
	return resSlice.Interface(), nil
}

func cloneReflectMap(rv reflect.Value, depth int, visited map[visitKey]any) (any, error) {
	if rv.IsNil() {
		return reflect.Zero(rv.Type()).Interface(), nil
	}
	if rv.Len() == 0 {
		return reflect.MakeMap(rv.Type()).Interface(), nil
	}

	visited = ensureVisited(visited)
	key := visitKey{ptr: rv.Pointer(), rtyp: rv.Type(), len: 0}
	if existing, ok := visited[key]; ok {
		return existing, nil
	}
	resMap := reflect.MakeMapWithSize(rv.Type(), rv.Len())
	visited[key] = resMap.Interface()
	keyType := rv.Type().Key()
	valType := rv.Type().Elem()
	iter := rv.MapRange()
	for iter.Next() {
		clonedK, err := cloneWithDepthAndVisited(iter.Key().Interface(), depth+1, visited)
		if err != nil {
			return nil, err
		}
		kSet, err := resolveClonedValue(clonedK, keyType)
		if err != nil {
			return nil, err
		}
		clonedV, err := cloneWithDepthAndVisited(iter.Value().Interface(), depth+1, visited)
		if err != nil {
			return nil, err
		}
		vSet, err := resolveClonedValue(clonedV, valType)
		if err != nil {
			return nil, err
		}
		resMap.SetMapIndex(kSet, vSet)
	}
	return resMap.Interface(), nil
}

// hibiKeyValue holds temporary data for serialization sorting
type hibiKeyValue struct {
	hash    uint32
	key     string
	valType uint8
	bytes   []byte
}

// MarshalAny serializes any Go value into the HIBI format.
// Returns the serialized bytes, type identifier, and error.
// A nil value, nil map, nil slice, or nil []byte marshals as TypeNull,
// preserving the distinction from empty-but-non-nil collections.
// On error, the returned bytes are nil and the type is TypeNull.
func MarshalAny(v any) ([]byte, uint8, error) {
	return marshalAnyWithDepth(v, 0)
}

func marshalAnyWithDepth(v any, depth int) ([]byte, uint8, error) {
	if depth > DefaultMaxDepth {
		return nil, TypeNull, ErrMaxDepthExceeded
	}
	if v == nil {
		return nil, TypeNull, nil
	}

	switch val := v.(type) {
	case int:
		buf := AlignedBuffer(8)
		*(*int64)(unsafe.Pointer(&buf[0])) = int64(val)
		return buf, TypeInt, nil
	case int64:
		buf := AlignedBuffer(8)
		*(*int64)(unsafe.Pointer(&buf[0])) = val
		return buf, TypeInt, nil
	case int32:
		buf := AlignedBuffer(8)
		*(*int64)(unsafe.Pointer(&buf[0])) = int64(val)
		return buf, TypeInt, nil
	case int16:
		buf := AlignedBuffer(8)
		*(*int64)(unsafe.Pointer(&buf[0])) = int64(val)
		return buf, TypeInt, nil
	case int8:
		buf := AlignedBuffer(8)
		*(*int64)(unsafe.Pointer(&buf[0])) = int64(val)
		return buf, TypeInt, nil
	case uint64:
		buf := AlignedBuffer(8)
		*(*uint64)(unsafe.Pointer(&buf[0])) = val
		return buf, TypeUint, nil
	case uint:
		buf := AlignedBuffer(8)
		*(*uint64)(unsafe.Pointer(&buf[0])) = uint64(val)
		return buf, TypeUint, nil
	case uint32:
		buf := AlignedBuffer(8)
		*(*uint64)(unsafe.Pointer(&buf[0])) = uint64(val)
		return buf, TypeUint, nil
	case uint16:
		buf := AlignedBuffer(8)
		*(*uint64)(unsafe.Pointer(&buf[0])) = uint64(val)
		return buf, TypeUint, nil
	case uint8:
		buf := AlignedBuffer(8)
		*(*uint64)(unsafe.Pointer(&buf[0])) = uint64(val)
		return buf, TypeUint, nil
	case float64:
		buf := AlignedBuffer(8)
		*(*float64)(unsafe.Pointer(&buf[0])) = val
		return buf, TypeFloat, nil
	case float32:
		buf := AlignedBuffer(8)
		*(*float64)(unsafe.Pointer(&buf[0])) = float64(val)
		return buf, TypeFloat, nil
	case bool:
		buf := AlignedBuffer(1)
		if val {
			buf[0] = 1
		}
		return buf, TypeBool, nil
	case string:
		if uint64(len(val)) > math.MaxUint32 {
			return nil, TypeNull, ErrSizeOverflow
		}
		buf := AlignedBuffer(len(val))
		copy(buf, val)
		return buf, TypeString, nil
	case []byte:
		if val == nil {
			return nil, TypeNull, nil
		}
		if uint64(len(val)) > math.MaxUint32 {
			return nil, TypeNull, ErrSizeOverflow
		}
		buf := AlignedBuffer(len(val))
		copy(buf, val)
		return buf, TypeBytes, nil
	case time.Time:
		buf := AlignedBuffer(8)
		*(*int64)(unsafe.Pointer(&buf[0])) = val.UnixNano()
		return buf, TypeInt, nil
	case [16]byte:
		buf := AlignedBuffer(16)
		copy(buf, val[:])
		return buf, TypeBytes, nil
	case *Dynamic:
		if val == nil || val.valType == TypeNull {
			return nil, TypeNull, nil
		}
		return val.buf, val.valType, nil
	case Dynamic:
		if val.valType == TypeNull {
			return nil, TypeNull, nil
		}
		return val.buf, val.valType, nil
	case map[string]any:
		if val == nil {
			return nil, TypeNull, nil
		}
		b, err := marshalMap(val, depth)
		if err != nil {
			return nil, TypeNull, err
		}
		return b, TypeMap, nil
	default:
		// Reflection fallback for other types (e.g. slices, structs)
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Map {
			if rv.IsNil() {
				return nil, TypeNull, nil
			}
			if rv.Type().Key().Kind() != reflect.String {
				return nil, TypeNull, fmt.Errorf("litz.MarshalAny: unsupported map key type %s (only map[string]T is supported)", rv.Type().Key().Kind())
			}
			m := make(map[string]any)
			for _, key := range rv.MapKeys() {
				m[key.String()] = rv.MapIndex(key).Interface()
			}
			b, err := marshalMap(m, depth)
			if err != nil {
				return nil, TypeNull, err
			}
			return b, TypeMap, nil
		}
		if rv.Kind() == reflect.Slice {
			if rv.IsNil() {
				return nil, TypeNull, nil
			}
			b, err := marshalSlice(rv, depth)
			if err != nil {
				return nil, TypeNull, err
			}
			return b, TypeSlice, nil
		}
		return nil, TypeNull, fmt.Errorf("litz.MarshalAny: unsupported type %T", v)
	}
}

func marshalMap(m map[string]any, depth int) ([]byte, error) {
	numEntries := len(m)
	if numEntries == 0 {
		buf := make([]byte, 4)
		*(*uint32)(unsafe.Pointer(&buf[0])) = 0
		return buf, nil
	}

	elements := make([]hibiKeyValue, 0, numEntries)
	for k, v := range m {
		if len(k) > 255 {
			return nil, fmt.Errorf("litz.marshalMap: key length %d exceeds maximum of 255 bytes", len(k))
		}
		valBytes, valType, err := marshalAnyWithDepth(v, depth+1)
		if err != nil {
			return nil, err
		}
		if uint64(len(valBytes)) > math.MaxUint32 {
			return nil, ErrSizeOverflow
		}
		elements = append(elements, hibiKeyValue{
			hash:    HashKey(k),
			key:     k,
			valType: valType,
			bytes:   valBytes,
		})
	}

	// Sort by hash to enable O(log N) binary search
	sort.Slice(elements, func(i, j int) bool {
		return elements[i].hash < elements[j].hash
	})

	if uint64(numEntries) > (math.MaxUint32-4)/16 {
		return nil, ErrSizeOverflow
	}
	indexSize := 4 + numEntries*16
	var payloadSize uint64
	for _, el := range elements {
		payloadSize += uint64(len(el.key)) + uint64(len(el.bytes))
		if payloadSize > math.MaxUint32 {
			return nil, ErrSizeOverflow
		}
	}

	totalSize64 := uint64(indexSize) + payloadSize
	if totalSize64 > math.MaxUint32 || totalSize64 > uint64(math.MaxInt) {
		return nil, ErrSizeOverflow
	}
	totalSize := int(totalSize64)
	buf := AlignedBuffer(totalSize)

	// Write number of entries
	*(*uint32)(unsafe.Pointer(&buf[0])) = uint32(numEntries)

	currentOffset := uint32(indexSize)
	for i, el := range elements {
		entryOffset := 4 + i*16
		entryPtr := unsafe.Pointer(&buf[entryOffset])

		keyLen := uint32(len(el.key))
		valLen := uint32(len(el.bytes))

		if uint64(currentOffset)+uint64(keyLen)+uint64(valLen) > math.MaxUint32 {
			return nil, ErrSizeOverflow
		}

		// Write Hash
		*(*uint32)(entryPtr) = el.hash
		// Write Offset (Value starts after key string)
		*(*uint32)(unsafe.Add(entryPtr, 4)) = currentOffset + keyLen
		// Write Length
		*(*uint32)(unsafe.Add(entryPtr, 8)) = valLen
		// Write Type
		*(*uint8)(unsafe.Add(entryPtr, 12)) = el.valType
		// Write KeyLength
		*(*uint8)(unsafe.Add(entryPtr, 13)) = uint8(keyLen)

		// Copy key string to payload
		copy(buf[currentOffset:currentOffset+keyLen], el.key)
		// Copy value bytes right after key
		copy(buf[currentOffset+keyLen:currentOffset+keyLen+valLen], el.bytes)

		currentOffset += keyLen + valLen
	}

	return buf, nil
}

func marshalSlice(rv reflect.Value, depth int) ([]byte, error) {
	numElements := rv.Len()
	if numElements == 0 {
		buf := make([]byte, 8)
		*(*uint32)(unsafe.Pointer(&buf[0])) = 0
		buf[4] = TypeNull
		return buf, nil
	}

	// Prevent Integer Overflow
	if uint64(numElements) > (math.MaxUint32-8)/8 {
		return nil, ErrSizeOverflow
	}

	// Dynamic slice serialization:
	// Header: 8 bytes (4B element count, 1B element type, 3B padding)
	// Array: numElements * 8B entries (4B offset, 4B length)
	// Followed by raw payloads
	indexSize := 8 + numElements*8
	payloads := make([][]byte, numElements)
	var eltType uint8 = TypeNull
	var totalPayloadSize uint64
	for i := 0; i < numElements; i++ {
		b, t, err := marshalAnyWithDepth(rv.Index(i).Interface(), depth+1)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			eltType = t
		} else if t != eltType {
			return nil, fmt.Errorf("litz.marshalSlice: heterogeneous slice element type %d does not match first element type %d", t, eltType)
		}
		if uint64(len(b)) > math.MaxUint32 {
			return nil, ErrSizeOverflow
		}
		payloads[i] = b
		totalPayloadSize += uint64(len(b))
		if totalPayloadSize > math.MaxUint32 {
			return nil, ErrSizeOverflow
		}
	}

	totalSize64 := uint64(indexSize) + totalPayloadSize
	if totalSize64 > math.MaxUint32 || totalSize64 > uint64(math.MaxInt) {
		return nil, ErrSizeOverflow
	}
	totalSize := int(totalSize64)
	buf := AlignedBuffer(totalSize)

	// Write element count
	*(*uint32)(unsafe.Pointer(&buf[0])) = uint32(numElements)
	// Write element type
	buf[4] = eltType

	currentOffset := uint32(indexSize)

	for i, p := range payloads {
		entryOffset := 8 + i*8
		entryPtr := unsafe.Pointer(&buf[entryOffset])

		pLen := uint32(len(p))
		if uint64(currentOffset)+uint64(pLen) > math.MaxUint32 {
			return nil, ErrSizeOverflow
		}

		*(*uint32)(entryPtr) = currentOffset
		*(*uint32)(unsafe.Add(entryPtr, 4)) = pLen

		copy(buf[currentOffset:currentOffset+pLen], p)
		currentOffset += pLen
	}

	return buf, nil
}

// Helper methods for swizzling pointer offsets in code generated code

// StringSwizzle converts an offset in buf to a valid Go string.
// WARNING: The returned string points directly into the buffer memory.
// The buffer MUST outlive the returned string to avoid use-after-free corruption.
func StringSwizzle(buf []byte, offset uintptr, length int) string {
	if length <= 0 || offset > uintptr(len(buf)) || length > len(buf)-int(offset) {
		return ""
	}
	return unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(&buf[0]), offset)), length)
}

// StringSwizzleUnchecked is an unchecked variant of StringSwizzle.
// Re-uses direct string backing arrays without runtime bounds checking.
// WARNING: Calling this with a corrupted or malicious offset will trigger a segmentation fault or memory read violation.
func StringSwizzleUnchecked(buf []byte, offset uintptr, length int) string {
	if length <= 0 {
		return ""
	}
	return unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(&buf[0]), offset)), length)
}

// SliceSwizzle converts an offset in buf to a valid Go slice.
// WARNING: The returned slice points directly into the buffer memory.
func SliceSwizzle[T any](buf []byte, offset uintptr, length int) []T {
	if length <= 0 {
		return nil
	}
	var empty T
	elementSize := int(unsafe.Sizeof(empty))
	if elementSize == 0 {
		return nil
	}
	align := unsafe.Alignof(empty)
	if offset > uintptr(len(buf)) || length > (len(buf)-int(offset))/elementSize {
		return nil
	}
	if (uintptr(unsafe.Pointer(&buf[0]))+offset)%align != 0 {
		return nil
	}
	return unsafe.Slice((*T)(unsafe.Add(unsafe.Pointer(&buf[0]), offset)), length)
}

// Interface converts the Dynamic value back to a standard Go interface representation.
func (d *Dynamic) Interface() any {
	if d == nil {
		return nil
	}
	return d.interfaceValueWithDepth(0)
}

func (d Dynamic) interfaceValue() any {
	return d.interfaceValueWithDepth(0)
}

func (d Dynamic) interfaceValueWithDepth(depth int) any {
	if depth > DefaultMaxDepth || d.valType == TypeNull {
		return nil
	}
	switch d.valType {
	case TypeNull:
		return nil
	case TypeInt:
		return d.Int()
	case TypeUint:
		return d.Uint()
	case TypeFloat:
		return d.Float()
	case TypeBool:
		return d.Bool()
	case TypeString:
		return d.String()
	case TypeBytes:
		return d.Bytes()
	case TypeMap:
		keys := d.Keys()
		m := make(map[string]any, len(keys))
		for _, k := range keys {
			if val, ok := d.GetView(k); ok {
				m[k] = val.interfaceValueWithDepth(depth + 1)
			}
		}
		return m
	case TypeSlice:
		elements := d.Slice()
		s := make([]any, len(elements))
		for i, el := range elements {
			if el != nil {
				s[i] = el.interfaceValueWithDepth(depth + 1)
			}
		}
		return s
	default:
		return nil
	}
}

// ToMap converts the Dynamic object back to a standard Go map[string]any.
// Returns an error if the underlying value is not a HIBI map.
func (d *Dynamic) ToMap() (map[string]any, error) {
	if d.IsNil() || d.valType != TypeMap {
		typ := uint8(TypeNull)
		if d != nil {
			typ = d.valType
		}
		return nil, fmt.Errorf("litz.Dynamic: value type %d is not a map", typ)
	}
	return d.Interface().(map[string]any), nil
}

// ToSlice converts the Dynamic object back to a standard Go []any.
// Returns an error if the underlying value is not a HIBI slice.
func (d *Dynamic) ToSlice() ([]any, error) {
	if d.IsNil() || d.valType != TypeSlice {
		typ := uint8(TypeNull)
		if d != nil {
			typ = d.valType
		}
		return nil, fmt.Errorf("litz.Dynamic: value type %d is not a slice", typ)
	}
	return d.Interface().([]any), nil
}
