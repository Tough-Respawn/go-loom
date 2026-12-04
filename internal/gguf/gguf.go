// Package gguf lit l'en-tête d'un GGUF (paires clé/valeur et catalogue des tenseurs),
// jamais les données, depuis un fichier local ou par requêtes HTTP partielles (CAL-17,
// CAL-26). Un seul lecteur pour les deux chemins.
package gguf

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
)

// Bornes de gguf.cpp : au-delà, llama-server rejette aussi le fichier.
const (
	maxString    = 1 << 30
	maxElements  = 1 << 30
	maxDims      = 4
	keepArrayMax = 4096
)

// ErrUnknownType : type de valeur que ce lecteur ne connaît pas. Le fichier peut être
// plus récent que lui, pas invalide.
var ErrUnknownType = errors.New("type de valeur GGUF inconnu")

// Tensor est une entrée du catalogue ; Size = écart à l'offset suivant (le dernier :
// fin du fichier), exact même pour un type ggml inconnu.
type Tensor struct {
	Name         string
	Type         uint32
	Elems        uint64
	Offset, Size uint64
}

// File est un en-tête lu. KV : entiers en int64, flottants en float64, bool, string,
// tableaux courts en []any ; tableau long ou du tokenizer : clé présente, valeur nil.
type File struct {
	Version   uint32
	KV        map[string]any
	Tensors   []Tensor // triés par offset
	DataStart int64
	FileSize  int64
}

// Open lit l'en-tête d'un fichier local.
func Open(path string) (*File, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	fi, err := fh.Stat()
	if err != nil {
		return nil, err
	}
	return Read(fh, fi.Size())
}

// Read lit un en-tête depuis r ; size est la taille totale du fichier.
func Read(r io.Reader, size int64) (*File, error) {
	return read(r, func() int64 { return size })
}

func read(r io.Reader, size func() int64) (*File, error) {
	p := &parser{r: bufio.NewReaderSize(r, 1<<16)}
	f, err := p.file()
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			err = fmt.Errorf("en-tête GGUF tronqué : en-tête corrompu")
		}
		return nil, err
	}
	align := int64(32)
	if v, ok := f.KV["general.alignment"]; ok {
		n, isInt := v.(int64)
		if !isInt || n <= 0 || n&(n-1) != 0 {
			return nil, fmt.Errorf("general.alignment invalide (%v) : en-tête corrompu", v)
		}
		align = n
	}
	f.DataStart = (p.pos + align - 1) / align * align
	f.FileSize = size()
	sort.SliceStable(f.Tensors, func(i, j int) bool { return f.Tensors[i].Offset < f.Tensors[j].Offset })
	dataSize := uint64(max(0, f.FileSize-f.DataStart))
	for i := range f.Tensors {
		end := dataSize
		if i+1 < len(f.Tensors) {
			end = f.Tensors[i+1].Offset
		}
		if end > f.Tensors[i].Offset {
			f.Tensors[i].Size = end - f.Tensors[i].Offset
		}
	}
	return f, nil
}

type parser struct {
	r   *bufio.Reader
	pos int64
	buf [8]byte
}

func (p *parser) n(k int) ([]byte, error) {
	if _, err := io.ReadFull(p.r, p.buf[:k]); err != nil {
		return nil, err
	}
	p.pos += int64(k)
	return p.buf[:k], nil
}

func (p *parser) u32() (uint32, error) {
	b, err := p.n(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}

func (p *parser) u64() (uint64, error) {
	b, err := p.n(8)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b), nil
}

// str lit une chaîne ; keep = false la traverse sans l'allouer.
func (p *parser) str(keep bool) (string, error) {
	n, err := p.u64()
	if err != nil {
		return "", err
	}
	if n > maxString {
		return "", fmt.Errorf("chaîne GGUF de %d octets : en-tête corrompu", n)
	}
	if !keep {
		k, err := io.CopyN(io.Discard, p.r, int64(n))
		p.pos += k
		return "", err
	}
	// Lecture progressive : une longueur sous la borne mais au-delà du fichier
	// n'alloue pas d'un coup.
	b, err := io.ReadAll(io.LimitReader(p.r, int64(n)))
	p.pos += int64(len(b))
	if err == nil && uint64(len(b)) != n {
		err = io.ErrUnexpectedEOF
	}
	return string(b), err
}

var scalarSize = map[uint32]int{0: 1, 1: 1, 2: 2, 3: 2, 4: 4, 5: 4, 6: 4, 7: 1, 10: 8, 11: 8, 12: 8}

func (p *parser) value(t uint32, keep bool) (any, error) {
	switch t {
	case 8:
		return p.str(keep)
	case 9:
		it, err := p.u32()
		if err != nil {
			return nil, err
		}
		count, err := p.u64()
		if err != nil {
			return nil, err
		}
		if count > maxElements {
			return nil, fmt.Errorf("tableau GGUF de %d éléments : en-tête corrompu", count)
		}
		keep = keep && count <= keepArrayMax
		var out []any
		for range count {
			v, err := p.value(it, keep)
			if err != nil {
				return nil, err
			}
			if keep {
				out = append(out, v)
			}
		}
		if !keep {
			return nil, nil
		}
		return out, nil
	}
	size, ok := scalarSize[t]
	if !ok {
		return nil, fmt.Errorf("%w : %d", ErrUnknownType, t)
	}
	b, err := p.n(size)
	if err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	switch t {
	case 0:
		return int64(b[0]), nil
	case 1:
		return int64(int8(b[0])), nil
	case 2:
		return int64(le.Uint16(b)), nil
	case 3:
		return int64(int16(le.Uint16(b))), nil
	case 4:
		return int64(le.Uint32(b)), nil
	case 5:
		return int64(int32(le.Uint32(b))), nil
	case 6:
		return float64(math.Float32frombits(le.Uint32(b))), nil
	case 7:
		return b[0] != 0, nil
	case 10:
		return int64(le.Uint64(b)), nil
	case 11:
		return int64(le.Uint64(b)), nil
	}
	return math.Float64frombits(le.Uint64(b)), nil
}

func (p *parser) file() (*File, error) {
	magic, err := p.n(4)
	if err != nil {
		return nil, err
	}
	if string(magic) != "GGUF" {
		return nil, errors.New("pas un fichier GGUF")
	}
	f := &File{KV: map[string]any{}}
	if f.Version, err = p.u32(); err != nil {
		return nil, err
	}
	if f.Version < 2 {
		return nil, fmt.Errorf("GGUF v%d non géré", f.Version)
	}
	nt, err := p.u64()
	if err != nil {
		return nil, err
	}
	nkv, err := p.u64()
	if err != nil {
		return nil, err
	}
	for range nkv {
		key, err := p.str(true)
		if err != nil {
			return nil, err
		}
		t, err := p.u32()
		if err != nil {
			return nil, err
		}
		if f.KV[key], err = p.value(t, !strings.HasPrefix(key, "tokenizer.")); err != nil {
			return nil, err
		}
	}
	for range nt {
		var t Tensor
		if t.Name, err = p.str(true); err != nil {
			return nil, err
		}
		dims, err := p.u32()
		if err != nil {
			return nil, err
		}
		if dims > maxDims {
			return nil, fmt.Errorf("tenseur GGUF à %d dimensions : en-tête corrompu", dims)
		}
		t.Elems = 1
		for range dims {
			d, err := p.u64()
			if err != nil {
				return nil, err
			}
			t.Elems *= d
		}
		if t.Type, err = p.u32(); err != nil {
			return nil, err
		}
		if t.Offset, err = p.u64(); err != nil {
			return nil, err
		}
		f.Tensors = append(f.Tensors, t)
	}
	return f, nil
}

// chunk : taille d'une requête partielle (CAL-17) ; la première est plus petite, de quoi
// couvrir l'en-tête d'une partie sans tokenizer (l'engram seul : moins de 1 Kio).
const (
	chunk      = 4 << 20
	firstChunk = 256 << 10
)

// ReadURL lit l'en-tête d'un GGUF distant par requêtes `Range` (256 Kio, puis 4 Mio) ;
// la taille totale vient de `Content-Range`. Coût mesuré dans Loom : environ 11 Mio par
// en-tête portant le tokenizer.
func ReadURL(ctx context.Context, c *http.Client, url string) (*File, error) {
	rr := &rangeReader{ctx: ctx, c: c, url: url}
	return read(rr, func() int64 { return rr.total })
}

type rangeReader struct {
	ctx   context.Context
	c     *http.Client
	url   string
	pos   int64
	total int64
	buf   []byte
}

func (rr *rangeReader) Read(b []byte) (int, error) {
	if len(rr.buf) == 0 {
		if rr.total > 0 && rr.pos >= rr.total {
			return 0, io.EOF
		}
		req, err := http.NewRequestWithContext(rr.ctx, http.MethodGet, rr.url, nil)
		if err != nil {
			return 0, err
		}
		n := int64(chunk)
		if rr.pos == 0 {
			n = firstChunk
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", rr.pos, rr.pos+n-1))
		req.Header.Set("User-Agent", "loom")
		resp, err := rr.c.Do(req)
		if err != nil {
			return 0, err
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, n))
		resp.Body.Close()
		if err != nil {
			return 0, err
		}
		if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
			return 0, fmt.Errorf("HTTP %d sur %s", resp.StatusCode, rr.url)
		}
		if cr := resp.Header.Get("Content-Range"); cr != "" {
			if i := strings.LastIndexByte(cr, '/'); i >= 0 {
				rr.total, _ = strconv.ParseInt(cr[i+1:], 10, 64)
			}
		}
		if len(data) == 0 {
			return 0, io.EOF
		}
		rr.buf = data
		rr.pos += int64(len(data))
	}
	n := copy(b, rr.buf)
	rr.buf = rr.buf[n:]
	return n, nil
}
