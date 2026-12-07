package media

import (
	"bytes"
	"cmp"
	bin "encoding/binary"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

const (
	mp4FormatName = "QuickTime / MOV"

	maxMP4LeafSize          = 16 << 20 // cap per-atom metadata/table reads
	maxMP4CoverSize         = 64 << 20 // cap embedded cover extraction
	maxMP4ChapterSampleSize = 64 << 10 // cap single QuickTime chapter text sample
	maxMP4Chapters          = 10000    // cap chapter count against malformed tables
)

type mp4Box struct {
	typ       string
	start     int64
	dataStart int64
	end       int64
}

type mp4BoxRange struct {
	start int64
	end   int64
}

type mp4Track struct {
	id            uint32
	enabled       bool
	handler       string
	timescale     uint32
	duration      float64
	language      string
	codec         string
	channels      int64
	channelLayout string
	avgBitrate    int64
	chapTrackIDs  []uint32

	// Sample table ranges for chapter tracks; parsed only when referenced by tref/chap.
	stts mp4BoxRange
	stsc mp4BoxRange
	stco mp4BoxRange
	co64 mp4BoxRange
	stsz mp4BoxRange
}

func probeMP4(f *os.File, size int64) (*AudioProbe, bool) {
	if f == nil || size < 8 {
		return nil, false
	}

	var (
		hasFtyp      bool
		hasMoov      bool
		mvhdDuration float64
		tracks       []mp4Track
		tags         = make(map[string]string)
		coverCodec   string
		neroChaps    []AudioChapter
	)

	for off := int64(0); off+8 <= size; {
		box, ok := readMP4BoxHeader(f, off, size)
		if !ok {
			break
		}
		switch box.typ {
		case "ftyp":
			if box.end-box.start >= 12 {
				hasFtyp = true
			}
		case "moov":
			hasMoov = true
			parseMP4Moov(f, box.dataStart, box.end, &mvhdDuration, &tracks, tags, &coverCodec, &neroChaps)
		}
		if hasFtyp && hasMoov {
			break
		}
		off = box.end
	}

	if !hasFtyp || !hasMoov {
		return nil, false
	}

	audioTrack := selectMP4AudioTrack(tracks)
	if audioTrack == nil {
		return nil, false
	}

	duration := mvhdDuration
	if duration <= 0 {
		duration = audioTrack.duration
	}
	if duration <= 0 {
		return nil, false
	}

	out := &AudioProbe{
		Format:   mp4FormatName,
		Duration: duration,
		Chapters: make([]AudioChapter, 0),
	}

	if audioTrack.codec != "" {
		c := audioTrack.codec
		out.Codec = &c
	}
	if audioTrack.timescale > 0 {
		tb := fmt.Sprintf("1/%d", audioTrack.timescale)
		out.TimeBase = &tb
	}
	if audioTrack.avgBitrate > 0 {
		br := audioTrack.avgBitrate
		out.BitRate = &br
	} else if br := int64(float64(size) * 8 / duration); br > 0 {
		out.BitRate = &br
	}
	if audioTrack.channels > 0 {
		ch := audioTrack.channels
		out.Channels = &ch
	}
	if audioTrack.channelLayout != "" {
		cl := audioTrack.channelLayout
		out.ChannelLayout = &cl
	}
	if audioTrack.language != "" {
		lang := audioTrack.language
		out.Language = &lang
	}
	if coverCodec != "" {
		cc := coverCodec
		out.EmbeddedCoverArt = &cc
	}

	out.MetaTags = ParseMetaTags(tags)
	out.TrackNumFromMeta = LeadingNumber(out.MetaTags.Track)
	out.DiscNumFromMeta = LeadingNumber(out.MetaTags.Disc)

	chapters := parseMP4QuickTimeChapters(f, size, audioTrack.chapTrackIDs, tracks)
	if len(chapters) == 0 && len(neroChaps) > 0 {
		chapters = finalizeNeroChapters(neroChaps, duration)
	}
	if len(chapters) > 0 {
		slices.SortStableFunc(chapters, func(a, b AudioChapter) int { return cmp.Compare(a.Start, b.Start) })
		for i := range chapters {
			chapters[i].ID = int64(i)
		}
		out.Chapters = chapters
	}

	return out, true
}

func extractCoverMP4(f *os.File, size int64) (data []byte, codec string, ok bool) {
	if f == nil || size < 8 {
		return nil, "", false
	}

	var hasFtyp bool
	for off := int64(0); off+8 <= size; {
		box, boxOK := readMP4BoxHeader(f, off, size)
		if !boxOK {
			break
		}
		switch box.typ {
		case "ftyp":
			if box.end-box.start >= 12 {
				hasFtyp = true
			}
		case "moov":
			if !hasFtyp {
				return nil, "", false
			}
			return findCoverInMoov(f, box.dataStart, box.end)
		}
		off = box.end
	}
	return nil, "", false
}

func seekReadExact(f *os.File, off int64, buf []byte) bool {
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return false
	}
	_, err := io.ReadFull(f, buf)
	return err == nil
}

func seekReadBounded(f *os.File, start, end, limit int64) ([]byte, bool) {
	n := end - start
	if n <= 0 || n > limit {
		return nil, false
	}
	buf := make([]byte, int(n))
	if !seekReadExact(f, start, buf) {
		return nil, false
	}
	return buf, true
}

func readMP4BoxHeader(f *os.File, off, limit int64) (mp4Box, bool) {
	if off < 0 || off+8 > limit {
		return mp4Box{}, false
	}
	var hdr [8]byte
	if !seekReadExact(f, off, hdr[:]) {
		return mp4Box{}, false
	}
	sz32 := bin.BigEndian.Uint32(hdr[0:4])
	typ := string(hdr[4:8])

	var dataStart, end int64
	switch sz32 {
	case 0:
		dataStart = off + 8
		end = limit
	case 1:
		if off+16 > limit {
			return mp4Box{}, false
		}
		var ext [8]byte
		if !seekReadExact(f, off+8, ext[:]) {
			return mp4Box{}, false
		}
		sz64 := bin.BigEndian.Uint64(ext[:])
		if sz64 < 16 || sz64 > uint64(limit-off) {
			return mp4Box{}, false
		}
		dataStart = off + 16
		end = off + int64(sz64)
	default:
		if sz32 < 8 || int64(sz32) > limit-off {
			return mp4Box{}, false
		}
		dataStart = off + 8
		end = off + int64(sz32)
	}
	return mp4Box{typ: typ, start: off, dataStart: dataStart, end: end}, true
}

func parseMP4Moov(
	f *os.File,
	start, end int64,
	mvhdDuration *float64,
	tracks *[]mp4Track,
	tags map[string]string,
	coverCodec *string,
	neroChaps *[]AudioChapter,
) {
	for off := start; off+8 <= end; {
		box, ok := readMP4BoxHeader(f, off, end)
		if !ok {
			break
		}
		switch box.typ {
		case "mvhd":
			if buf, ok := seekReadBounded(f, box.dataStart, box.end, 256); ok {
				*mvhdDuration = parseMP4Mvhd(buf)
			}
		case "trak":
			*tracks = append(*tracks, parseMP4Track(f, box.dataStart, box.end))
		case "udta":
			parseMP4Udta(f, box.dataStart, box.end, tags, coverCodec, neroChaps)
		case "meta":
			parseMP4Meta(f, box.dataStart, box.end, tags, coverCodec)
		}
		off = box.end
	}
}

func parseMP4Mvhd(buf []byte) float64 {
	if len(buf) < 20 {
		return 0
	}
	version := buf[0]
	var timescale uint32
	var dur uint64
	switch version {
	case 0:
		timescale = bin.BigEndian.Uint32(buf[12:16])
		rawDur := bin.BigEndian.Uint32(buf[16:20])
		if rawDur != 0xFFFFFFFF {
			dur = uint64(rawDur)
		}
	case 1:
		if len(buf) < 32 {
			return 0
		}
		timescale = bin.BigEndian.Uint32(buf[20:24])
		rawDur := bin.BigEndian.Uint64(buf[24:32])
		if rawDur != 0xFFFFFFFFFFFFFFFF {
			dur = rawDur
		}
	default:
		return 0
	}
	if timescale == 0 || dur == 0 {
		return 0
	}
	return float64(dur) / float64(timescale)
}

func parseMP4Track(f *os.File, start, end int64) mp4Track {
	var tr mp4Track
	for off := start; off+8 <= end; {
		box, ok := readMP4BoxHeader(f, off, end)
		if !ok {
			break
		}
		switch box.typ {
		case "tkhd":
			if buf, ok := seekReadBounded(f, box.dataStart, box.end, 256); ok {
				parseMP4Tkhd(buf, &tr)
			}
		case "tref":
			parseMP4Tref(f, box.dataStart, box.end, &tr)
		case "mdia":
			parseMP4Mdia(f, box.dataStart, box.end, &tr)
		}
		off = box.end
	}
	return tr
}

func parseMP4Tkhd(buf []byte, tr *mp4Track) {
	if len(buf) < 20 {
		return
	}
	tr.enabled = (buf[3] & 1) != 0
	switch buf[0] {
	case 0:
		tr.id = bin.BigEndian.Uint32(buf[12:16])
	case 1:
		if len(buf) >= 24 {
			tr.id = bin.BigEndian.Uint32(buf[20:24])
		}
	}
}

func parseMP4Tref(f *os.File, start, end int64, tr *mp4Track) {
	for off := start; off+8 <= end; {
		box, ok := readMP4BoxHeader(f, off, end)
		if !ok {
			break
		}
		if box.typ == "chap" {
			if buf, ok := seekReadBounded(f, box.dataStart, box.end, maxMP4LeafSize); ok {
				for i := 0; i+4 <= len(buf); i += 4 {
					tr.chapTrackIDs = append(tr.chapTrackIDs, bin.BigEndian.Uint32(buf[i:i+4]))
				}
			}
		}
		off = box.end
	}
}

func parseMP4Mdia(f *os.File, start, end int64, tr *mp4Track) {
	for off := start; off+8 <= end; {
		box, ok := readMP4BoxHeader(f, off, end)
		if !ok {
			break
		}
		switch box.typ {
		case "mdhd":
			if buf, ok := seekReadBounded(f, box.dataStart, box.end, 128); ok {
				parseMP4Mdhd(buf, tr)
			}
		case "hdlr":
			if buf, ok := seekReadBounded(f, box.dataStart, box.end, 256); ok && len(buf) >= 12 {
				tr.handler = string(buf[8:12])
			}
		case "minf":
			parseMP4Minf(f, box.dataStart, box.end, tr)
		}
		off = box.end
	}
}

func parseMP4Mdhd(buf []byte, tr *mp4Track) {
	if len(buf) < 24 {
		return
	}
	var timescale uint32
	var dur uint64
	var langOff int
	switch buf[0] {
	case 0:
		timescale = bin.BigEndian.Uint32(buf[12:16])
		rawDur := bin.BigEndian.Uint32(buf[16:20])
		if rawDur != 0xFFFFFFFF {
			dur = uint64(rawDur)
		}
		langOff = 20
	case 1:
		if len(buf) < 36 {
			return
		}
		timescale = bin.BigEndian.Uint32(buf[20:24])
		rawDur := bin.BigEndian.Uint64(buf[24:32])
		if rawDur != 0xFFFFFFFFFFFFFFFF {
			dur = rawDur
		}
		langOff = 32
	default:
		return
	}
	tr.timescale = timescale
	if timescale > 0 && dur > 0 {
		tr.duration = float64(dur) / float64(timescale)
	}
	if langOff+2 <= len(buf) {
		tr.language = decodeISO6392(bin.BigEndian.Uint16(buf[langOff : langOff+2]))
	}
}

func decodeISO6392(packed uint16) string {
	c1 := (packed >> 10) & 0x1F
	c2 := (packed >> 5) & 0x1F
	c3 := packed & 0x1F
	if c1 < 1 || c1 > 26 || c2 < 1 || c2 > 26 || c3 < 1 || c3 > 26 {
		return ""
	}
	return string([]byte{byte(c1 + 0x60), byte(c2 + 0x60), byte(c3 + 0x60)})
}

func parseMP4Minf(f *os.File, start, end int64, tr *mp4Track) {
	for off := start; off+8 <= end; {
		box, ok := readMP4BoxHeader(f, off, end)
		if !ok {
			break
		}
		if box.typ == "stbl" {
			parseMP4Stbl(f, box.dataStart, box.end, tr)
		}
		off = box.end
	}
}

func parseMP4Stbl(f *os.File, start, end int64, tr *mp4Track) {
	for off := start; off+8 <= end; {
		box, ok := readMP4BoxHeader(f, off, end)
		if !ok {
			break
		}
		switch box.typ {
		case "stsd":
			if tr.handler == "soun" {
				if buf, ok := seekReadBounded(f, box.dataStart, box.end, maxMP4LeafSize); ok {
					parseMP4AudioStsd(buf, tr)
				}
			}
		case "stts":
			tr.stts = mp4BoxRange{box.dataStart, box.end}
		case "stsc":
			tr.stsc = mp4BoxRange{box.dataStart, box.end}
		case "stco":
			tr.stco = mp4BoxRange{box.dataStart, box.end}
		case "co64":
			tr.co64 = mp4BoxRange{box.dataStart, box.end}
		case "stsz":
			tr.stsz = mp4BoxRange{box.dataStart, box.end}
		}
		off = box.end
	}
}

func parseMP4AudioStsd(buf []byte, tr *mp4Track) {
	if len(buf) < 8 {
		return
	}
	entryCount := bin.BigEndian.Uint32(buf[4:8])
	pos := 8
	for i := uint32(0); i < entryCount && pos+8 <= len(buf); i++ {
		entrySize := int(bin.BigEndian.Uint32(buf[pos : pos+4]))
		if entrySize < 8 || pos+entrySize > len(buf) {
			break
		}
		entry := buf[pos : pos+entrySize]
		fourcc := string(entry[4:8])
		codec := mapMP4AudioCodec(fourcc)
		if codec == "" {
			pos += entrySize
			continue
		}
		tr.codec = codec
		if len(entry) >= 36 {
			qtVer := bin.BigEndian.Uint16(entry[16:18])
			ch := int64(bin.BigEndian.Uint16(entry[24:26]))
			hdrLen := 36
			switch qtVer {
			case 1:
				hdrLen = 52
			case 2:
				hdrLen = 72
				if len(entry) >= 52 {
					if v2Ch := int64(bin.BigEndian.Uint32(entry[48:52])); v2Ch > 0 {
						ch = v2Ch
					}
				}
			}
			if ch > 0 {
				tr.channels = ch
			}
			if hdrLen < len(entry) {
				parseMP4AudioEntryChildren(entry[hdrLen:], tr)
			}
		}
		switch tr.channels {
		case 1:
			tr.channelLayout = "mono"
		case 2:
			tr.channelLayout = "stereo"
		}
		break
	}
}

func mapMP4AudioCodec(fourcc string) string {
	switch fourcc {
	case "mp4a":
		return "aac"
	case "Opus":
		return "opus"
	case "fLaC":
		return "flac"
	case "alac":
		return "alac"
	case ".mp3":
		return "mp3"
	default:
		return ""
	}
}

func parseMP4AudioEntryChildren(buf []byte, tr *mp4Track) {
	for pos := 0; pos+8 <= len(buf); {
		sz := int(bin.BigEndian.Uint32(buf[pos : pos+4]))
		if sz < 8 || pos+sz > len(buf) {
			break
		}
		typ := string(buf[pos+4 : pos+8])
		payload := buf[pos+8 : pos+sz]
		switch typ {
		case "esds":
			if len(payload) > 4 {
				parseMP4Esds(payload[4:], tr)
			}
		case "wave":
			parseMP4AudioEntryChildren(payload, tr)
		case "dOps":
			if len(payload) >= 2 && payload[1] > 0 {
				tr.channels = int64(payload[1])
			}
		case "dfLa":
			// FullBox (4) + METADATA_BLOCK_HEADER (4) + STREAMINFO (>=34); channels at +12 bits 1..3.
			if len(payload) >= 21 {
				ch := int64((payload[20]>>1)&0x07) + 1
				if ch > 0 {
					tr.channels = ch
				}
			}
		case "alac":
			// FullBox (4) + 24-byte ALACSpecificConfig; numChannels at payload[13].
			if len(payload) >= 14 && payload[13] > 0 {
				tr.channels = int64(payload[13])
			}
		case "btrt":
			if len(payload) >= 12 && tr.avgBitrate == 0 {
				if avg := int64(bin.BigEndian.Uint32(payload[8:12])); avg > 0 {
					tr.avgBitrate = avg
				}
			}
		}
		pos += sz
	}
}

func parseMP4Esds(buf []byte, tr *mp4Track) {
	pos := 0
	for pos < len(buf) {
		tag := buf[pos]
		pos++
		length, n := readMP4DescrLen(buf[pos:])
		if n == 0 || pos+n+length > len(buf) {
			return
		}
		pos += n
		body := buf[pos : pos+length]
		pos += length

		switch tag {
		case 0x03: // ES_DescrTag
			if len(body) < 3 {
				continue
			}
			flags := body[2]
			sub := 3
			if flags&0x80 != 0 {
				sub += 2
			}
			if flags&0x40 != 0 {
				if sub >= len(body) {
					continue
				}
				sub += 1 + int(body[sub])
			}
			if flags&0x20 != 0 {
				sub += 2
			}
			if sub < len(body) {
				parseMP4Esds(body[sub:], tr)
			}
		case 0x04: // DecoderConfigDescrTag
			if len(body) < 13 {
				continue
			}
			objType := body[0]
			if tr.codec == "aac" && (objType == 0x69 || objType == 0x6B) {
				tr.codec = "mp3"
			}
			if avg := int64(bin.BigEndian.Uint32(body[9:13])); avg > 0 {
				tr.avgBitrate = avg
			}
			if len(body) > 13 {
				parseMP4Esds(body[13:], tr)
			}
		case 0x05: // AudioSpecificConfig
			if tr.codec == "aac" {
				if ch := parseAACChannelConfig(body); ch > 0 {
					tr.channels = ch
				}
			}
		}
	}
}

func readMP4DescrLen(b []byte) (length, consumed int) {
	for i := 0; i < 4 && i < len(b); i++ {
		length = (length << 7) | int(b[i]&0x7F)
		consumed++
		if b[i]&0x80 == 0 {
			return length, consumed
		}
	}
	return 0, 0
}

func parseAACChannelConfig(asc []byte) int64 {
	if len(asc) < 2 {
		return 0
	}
	bits := uint64(asc[0])<<8 | uint64(asc[1])
	bitPos := 0
	readBits := func(n int) (uint32, bool) {
		if bitPos+n > len(asc)*8 {
			return 0, false
		}
		var val uint32
		for range n {
			byteIdx := bitPos / 8
			shift := 7 - (bitPos % 8)
			val = (val << 1) | uint32((asc[byteIdx]>>shift)&1)
			bitPos++
		}
		return val, true
	}
	_ = bits
	aot, ok := readBits(5)
	if !ok {
		return 0
	}
	if aot == 31 {
		if _, ok := readBits(6); !ok {
			return 0
		}
	}
	sfi, ok := readBits(4)
	if !ok {
		return 0
	}
	if sfi == 15 {
		if _, ok := readBits(24); !ok {
			return 0
		}
	}
	chCfg, ok := readBits(4)
	if !ok {
		return 0
	}
	switch {
	case chCfg >= 1 && chCfg <= 6:
		return int64(chCfg)
	case chCfg == 7:
		return 8
	default:
		return 0
	}
}

func selectMP4AudioTrack(tracks []mp4Track) *mp4Track {
	var fallback *mp4Track
	for i := range tracks {
		if tracks[i].handler != "soun" {
			continue
		}
		if tracks[i].enabled {
			return &tracks[i]
		}
		if fallback == nil {
			fallback = &tracks[i]
		}
	}
	return fallback
}

func parseMP4Udta(f *os.File, start, end int64, tags map[string]string, coverCodec *string, neroChaps *[]AudioChapter) {
	for off := start; off+8 <= end; {
		box, ok := readMP4BoxHeader(f, off, end)
		if !ok {
			break
		}
		switch box.typ {
		case "meta":
			parseMP4Meta(f, box.dataStart, box.end, tags, coverCodec)
		case "chpl":
			if buf, ok := seekReadBounded(f, box.dataStart, box.end, maxMP4LeafSize); ok {
				*neroChaps = parseNeroChpl(buf)
			}
		}
		off = box.end
	}
}

func mp4MetaChildrenStart(f *os.File, start, end int64) int64 {
	if end-start < 8 {
		return start
	}
	// ISO 14496-12 meta is a FullBox (4-byte version+flags before first child).
	// Some legacy QuickTime files omit version+flags. Probe +4 first.
	if end-(start+4) >= 8 {
		if b, ok := readMP4BoxHeader(f, start+4, end); ok && isKnownMetaChild(b.typ) {
			return start + 4
		}
	}
	return start
}

func isKnownMetaChild(typ string) bool {
	switch typ {
	case "hdlr", "keys", "ilst", "free", "mhdr":
		return true
	}
	return false
}

func parseMP4Meta(f *os.File, start, end int64, tags map[string]string, coverCodec *string) {
	var keys []string
	var ilstRange mp4BoxRange
	childStart := mp4MetaChildrenStart(f, start, end)
	for off := childStart; off+8 <= end; {
		box, ok := readMP4BoxHeader(f, off, end)
		if !ok {
			break
		}
		switch box.typ {
		case "keys":
			if buf, ok := seekReadBounded(f, box.dataStart, box.end, maxMP4LeafSize); ok {
				keys = parseMP4Keys(buf)
			}
		case "ilst":
			ilstRange = mp4BoxRange{box.dataStart, box.end}
		}
		off = box.end
	}
	if ilstRange.end > ilstRange.start {
		parseMP4Ilst(f, ilstRange.start, ilstRange.end, keys, tags, coverCodec)
	}
}

func parseMP4Keys(buf []byte) []string {
	if len(buf) < 8 {
		return nil
	}
	count := bin.BigEndian.Uint32(buf[4:8])
	if count > 10000 {
		return nil
	}
	keys := make([]string, 0, count)
	pos := 8
	for i := uint32(0); i < count && pos+8 <= len(buf); i++ {
		ksz := int(bin.BigEndian.Uint32(buf[pos : pos+4]))
		if ksz < 8 || pos+ksz > len(buf) {
			break
		}
		keys = append(keys, string(buf[pos+8:pos+ksz]))
		pos += ksz
	}
	return keys
}

func parseMP4Ilst(f *os.File, start, end int64, keys []string, tags map[string]string, coverCodec *string) {
	for off := start; off+8 <= end; {
		box, ok := readMP4BoxHeader(f, off, end)
		if !ok {
			break
		}
		switch box.typ {
		case "covr":
			if *coverCodec == "" {
				*coverCodec = sniffMP4CoverCodec(f, box.dataStart, box.end)
			}
		case "----":
			if buf, ok := seekReadBounded(f, box.dataStart, box.end, maxMP4LeafSize); ok {
				if name, val := parseMP4Freeform(buf); name != "" && val != "" {
					tags[name] = val
				}
			}
		default:
			if buf, ok := seekReadBounded(f, box.dataStart, box.end, maxMP4LeafSize); ok {
				key := resolveMP4IlstKey(box.typ, keys)
				if key != "" {
					if val := parseMP4IlstValue(box.typ, buf); val != "" {
						tags[key] = val
					}
				}
			}
		}
		off = box.end
	}
}

func resolveMP4IlstKey(typ string, keys []string) string {
	// QuickTime metadata keys box maps 1-based big-endian uint32 indices.
	if len(keys) > 0 && len(typ) == 4 {
		idx := bin.BigEndian.Uint32([]byte(typ))
		if idx >= 1 && int(idx) <= len(keys) {
			return keys[idx-1]
		}
	}
	switch typ {
	case "\xa9nam":
		return "title"
	case "sonm":
		return "title-sort"
	case "\xa9st3":
		return "subtitle"
	case "\xa9ART":
		return "artist"
	case "soar":
		return "artist-sort"
	case "aART":
		return "album_artist"
	case "\xa9alb":
		return "album"
	case "soal":
		return "album-sort"
	case "\xa9wrt":
		return "composer"
	case "\xa9pub":
		return "publisher"
	case "\xa9day":
		return "date"
	case "\xa9gen", "gnre":
		return "genre"
	case "\xa9cmt":
		return "comment"
	case "desc":
		return "description"
	case "ldes":
		return "synopsis"
	case "\xa9too":
		return "encoder"
	case "\xa9enc":
		return "encoded_by"
	case "\xa9grp":
		return "grouping"
	case "tvsh":
		return "show"
	case "tven":
		return "episode_id"
	case "\xa9mvn":
		return "mvnm"
	case "\xa9mvi":
		return "mvin"
	case "trkn":
		return "track"
	case "disk":
		return "disc"
	default:
		return ""
	}
}

func parseMP4Freeform(buf []byte) (name, value string) {
	var dataType uint32
	var payload []byte
	for pos := 0; pos+8 <= len(buf); {
		sz := int(bin.BigEndian.Uint32(buf[pos : pos+4]))
		if sz < 8 || pos+sz > len(buf) {
			break
		}
		typ := string(buf[pos+4 : pos+8])
		body := buf[pos+8 : pos+sz]
		switch typ {
		case "name":
			if len(body) > 4 {
				name = strings.TrimSpace(string(body[4:]))
			}
		case "data":
			if len(body) > 8 && len(payload) == 0 {
				dataType = bin.BigEndian.Uint32(body[0:4]) & 0xFFFFFF
				payload = body[8:]
			}
		}
		pos += sz
	}
	if name == "" || len(payload) == 0 {
		return "", ""
	}
	return name, decodeMP4DataPayload(dataType, payload)
}

func parseMP4IlstValue(atomType string, buf []byte) string {
	for pos := 0; pos+8 <= len(buf); {
		sz := int(bin.BigEndian.Uint32(buf[pos : pos+4]))
		if sz < 8 || pos+sz > len(buf) {
			break
		}
		typ := string(buf[pos+4 : pos+8])
		body := buf[pos+8 : pos+sz]
		if typ == "data" && len(body) >= 8 {
			dataType := bin.BigEndian.Uint32(body[0:4]) & 0xFFFFFF
			payload := body[8:]
			switch atomType {
			case "trkn", "disk":
				return formatMP4Tuple(payload)
			case "gnre":
				if dataType == 0 && len(payload) >= 2 {
					idx := int(bin.BigEndian.Uint16(payload[0:2]))
					if idx >= 1 && idx <= len(id3v1Genres) {
						return id3v1Genres[idx-1]
					}
				}
			}
			return decodeMP4DataPayload(dataType, payload)
		}
		pos += sz
	}
	return ""
}

func formatMP4Tuple(payload []byte) string {
	if len(payload) < 4 {
		return ""
	}
	num := bin.BigEndian.Uint16(payload[2:4])
	if num == 0 {
		return ""
	}
	if len(payload) >= 6 {
		if total := bin.BigEndian.Uint16(payload[4:6]); total > 0 {
			return fmt.Sprintf("%d/%d", num, total)
		}
	}
	return strconv.Itoa(int(num))
}

func decodeMP4DataPayload(dataType uint32, payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	switch dataType {
	case 1: // UTF-8
		return strings.TrimRight(string(payload), "\x00")
	case 2: // UTF-16BE
		return decodeUTF16BE(payload)
	case 21: // signed BE integer
		var v int64
		for _, b := range payload {
			v = (v << 8) | int64(b)
		}
		switch len(payload) {
		case 1:
			v = int64(int8(v))
		case 2:
			v = int64(int16(v))
		case 4:
			v = int64(int32(v))
		}
		return strconv.FormatInt(v, 10)
	case 22: // unsigned BE integer
		var v uint64
		for _, b := range payload {
			v = (v << 8) | uint64(b)
		}
		return strconv.FormatUint(v, 10)
	case 0:
		if len(payload) == 2 {
			return strconv.FormatUint(uint64(bin.BigEndian.Uint16(payload)), 10)
		}
		return strings.TrimRight(string(payload), "\x00")
	default:
		return strings.TrimRight(string(payload), "\x00")
	}
}

func decodeUTF16BE(b []byte) string {
	if len(b) < 2 {
		return ""
	}
	if b[0] == 0xFE && b[1] == 0xFF {
		b = b[2:]
	}
	u16 := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		val := bin.BigEndian.Uint16(b[i : i+2])
		if val == 0 {
			break
		}
		u16 = append(u16, val)
	}
	return string(utf16.Decode(u16))
}

func sniffMP4CoverCodec(f *os.File, start, end int64) string {
	for off := start; off+8 <= end; {
		box, ok := readMP4BoxHeader(f, off, end)
		if !ok {
			break
		}
		if box.typ == "data" && box.end-box.dataStart > 8 {
			var head [24]byte
			n := int(min(box.end-box.dataStart, int64(len(head))))
			if seekReadExact(f, box.dataStart, head[:n]) {
				dataType := bin.BigEndian.Uint32(head[0:4]) & 0xFFFFFF
				var hint string
				switch dataType {
				case 13:
					hint = "mjpeg"
				case 14:
					hint = "png"
				}
				if codec := sniffImageCodec(head[8:n], hint); codec != "" {
					return codec
				}
			}
		}
		off = box.end
	}
	return ""
}

func findCoverInMoov(f *os.File, start, end int64) ([]byte, string, bool) {
	for off := start; off+8 <= end; {
		box, ok := readMP4BoxHeader(f, off, end)
		if !ok {
			break
		}
		switch box.typ {
		case "udta":
			for uoff := box.dataStart; uoff+8 <= box.end; {
				ubox, uok := readMP4BoxHeader(f, uoff, box.end)
				if !uok {
					break
				}
				if ubox.typ == "meta" {
					if data, codec, found := findCoverInMeta(f, ubox.dataStart, ubox.end); found {
						return data, codec, true
					}
				}
				uoff = ubox.end
			}
		case "meta":
			if data, codec, found := findCoverInMeta(f, box.dataStart, box.end); found {
				return data, codec, true
			}
		}
		off = box.end
	}
	return nil, "", false
}

func findCoverInMeta(f *os.File, start, end int64) ([]byte, string, bool) {
	childStart := mp4MetaChildrenStart(f, start, end)
	for off := childStart; off+8 <= end; {
		box, ok := readMP4BoxHeader(f, off, end)
		if !ok {
			break
		}
		if box.typ == "ilst" {
			for ioff := box.dataStart; ioff+8 <= box.end; {
				ibox, iok := readMP4BoxHeader(f, ioff, box.end)
				if !iok {
					break
				}
				if ibox.typ == "covr" {
					for coff := ibox.dataStart; coff+8 <= ibox.end; {
						cbox, cok := readMP4BoxHeader(f, coff, ibox.end)
						if !cok {
							break
						}
						if cbox.typ == "data" && cbox.end-cbox.dataStart > 8 {
							buf, rok := seekReadBounded(f, cbox.dataStart, cbox.end, maxMP4CoverSize)
							if rok && len(buf) > 8 {
								dataType := bin.BigEndian.Uint32(buf[0:4]) & 0xFFFFFF
								var hint string
								switch dataType {
								case 13:
									hint = "mjpeg"
								case 14:
									hint = "png"
								}
								payload := buf[8:]
								if codec := sniffImageCodec(payload, hint); codec != "" {
									return payload, codec, true
								}
							}
						}
						coff = cbox.end
					}
				}
				ioff = ibox.end
			}
		}
		off = box.end
	}
	return nil, "", false
}

func parseNeroChpl(buf []byte) []AudioChapter {
	if len(buf) < 5 {
		return nil
	}
	version := buf[0]
	var count uint32
	var pos int
	if version == 0 {
		count = uint32(buf[4])
		pos = 5
	} else {
		if len(buf) < 9 {
			return nil
		}
		// Nero v1: 4 bytes version+flags, 1 byte reserved, 4 bytes count (or 4 reserved + 1 count; for <=255 both agree).
		count = bin.BigEndian.Uint32(buf[5:9])
		pos = 9
	}
	if count == 0 || count > maxMP4Chapters {
		return nil
	}
	chaps := make([]AudioChapter, 0, count)
	for i := uint32(0); i < count && pos+9 <= len(buf); i++ {
		ts := bin.BigEndian.Uint64(buf[pos : pos+8])
		titleLen := int(buf[pos+8])
		pos += 9
		if pos+titleLen > len(buf) {
			break
		}
		title := strings.TrimSpace(string(buf[pos : pos+titleLen]))
		pos += titleLen
		chaps = append(chaps, AudioChapter{
			Start: float64(ts) / 1e7,
			Title: title,
		})
	}
	return chaps
}

func finalizeNeroChapters(chaps []AudioChapter, totalDuration float64) []AudioChapter {
	slices.SortStableFunc(chaps, func(a, b AudioChapter) int { return cmp.Compare(a.Start, b.Start) })
	for i := range chaps {
		if i+1 < len(chaps) {
			chaps[i].End = chaps[i+1].Start
		} else if totalDuration > chaps[i].Start {
			chaps[i].End = totalDuration
		} else {
			chaps[i].End = chaps[i].Start
		}
	}
	return chaps
}

func parseMP4QuickTimeChapters(f *os.File, fileSize int64, chapIDs []uint32, tracks []mp4Track) []AudioChapter {
	if len(chapIDs) == 0 {
		return nil
	}
	var chapTrack *mp4Track
	for _, id := range chapIDs {
		for i := range tracks {
			if tracks[i].id == id && tracks[i].timescale > 0 {
				chapTrack = &tracks[i]
				break
			}
		}
		if chapTrack != nil {
			break
		}
	}
	if chapTrack == nil {
		return nil
	}

	sttsBuf, ok1 := seekReadBounded(f, chapTrack.stts.start, chapTrack.stts.end, maxMP4LeafSize)
	stscBuf, ok2 := seekReadBounded(f, chapTrack.stsc.start, chapTrack.stsc.end, maxMP4LeafSize)
	stszBuf, ok3 := seekReadBounded(f, chapTrack.stsz.start, chapTrack.stsz.end, maxMP4LeafSize)
	if !ok1 || !ok2 || !ok3 {
		return nil
	}

	var chunkOffsets []int64
	if chapTrack.co64.end > chapTrack.co64.start {
		if co64Buf, ok := seekReadBounded(f, chapTrack.co64.start, chapTrack.co64.end, maxMP4LeafSize); ok {
			chunkOffsets = parseMP4Co64(co64Buf)
		}
	} else if chapTrack.stco.end > chapTrack.stco.start {
		if stcoBuf, ok := seekReadBounded(f, chapTrack.stco.start, chapTrack.stco.end, maxMP4LeafSize); ok {
			chunkOffsets = parseMP4Stco(stcoBuf)
		}
	}
	if len(chunkOffsets) == 0 {
		return nil
	}

	deltas := parseMP4Stts(sttsBuf)
	stscEntries := parseMP4Stsc(stscBuf)
	sampleSizes, constSize := parseMP4Stsz(stszBuf)
	if len(deltas) == 0 || len(stscEntries) == 0 {
		return nil
	}

	totalSamples := len(deltas)
	if constSize == 0 && len(sampleSizes) < totalSamples {
		totalSamples = len(sampleSizes)
	}
	if totalSamples > maxMP4Chapters {
		totalSamples = maxMP4Chapters
	}

	chapters := make([]AudioChapter, 0, totalSamples)
	var curTS uint64
	sampleIdx := 0
	stscIdx := 0

	for chunkIdx := 0; chunkIdx < len(chunkOffsets) && sampleIdx < totalSamples; chunkIdx++ {
		chunkNum := uint32(chunkIdx + 1)
		for stscIdx+1 < len(stscEntries) && chunkNum >= stscEntries[stscIdx+1].firstChunk {
			stscIdx++
		}
		samplesInChunk := stscEntries[stscIdx].samplesPerChunk
		sampleOff := chunkOffsets[chunkIdx]

		for s := uint32(0); s < samplesInChunk && sampleIdx < totalSamples; s++ {
			sz := constSize
			if constSize == 0 {
				sz = sampleSizes[sampleIdx]
			}
			delta := deltas[sampleIdx]
			startSec := float64(curTS) / float64(chapTrack.timescale)
			curTS += uint64(delta)
			endSec := float64(curTS) / float64(chapTrack.timescale)
			sampleIdx++

			if sz < 2 || sampleOff < 0 || sampleOff+int64(sz) > fileSize {
				sampleOff += int64(sz)
				continue
			}
			readLen := min(int64(sz), maxMP4ChapterSampleSize)
			sampleBuf := make([]byte, int(readLen))
			if seekReadExact(f, sampleOff, sampleBuf) {
				title := parseQTChapterText(sampleBuf)
				chapters = append(chapters, AudioChapter{
					Start: startSec,
					End:   endSec,
					Title: title,
				})
			}
			sampleOff += int64(sz)
		}
	}

	return chapters
}

func parseQTChapterText(buf []byte) string {
	if len(buf) < 2 {
		return ""
	}
	textLen := int(bin.BigEndian.Uint16(buf[0:2]))
	if textLen == 0 || 2+textLen > len(buf) {
		return ""
	}
	raw := buf[2 : 2+textLen]
	if len(raw) >= 2 {
		if raw[0] == 0xFE && raw[1] == 0xFF {
			return strings.TrimSpace(decodeUTF16BE(raw))
		}
		if raw[0] == 0xFF && raw[1] == 0xFE {
			return strings.TrimSpace(decodeUTF16LE(raw[2:]))
		}
	}
	return strings.TrimSpace(string(bytes.TrimRight(raw, "\x00")))
}

func decodeUTF16LE(b []byte) string {
	u16 := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		val := bin.LittleEndian.Uint16(b[i : i+2])
		if val == 0 {
			break
		}
		u16 = append(u16, val)
	}
	return string(utf16.Decode(u16))
}

func parseMP4Stts(buf []byte) []uint32 {
	if len(buf) < 8 {
		return nil
	}
	count := bin.BigEndian.Uint32(buf[4:8])
	var deltas []uint32
	pos := 8
	for i := uint32(0); i < count && pos+8 <= len(buf) && len(deltas) < maxMP4Chapters; i++ {
		sc := bin.BigEndian.Uint32(buf[pos : pos+4])
		sd := bin.BigEndian.Uint32(buf[pos+4 : pos+8])
		pos += 8
		for j := uint32(0); j < sc && len(deltas) < maxMP4Chapters; j++ {
			deltas = append(deltas, sd)
		}
	}
	return deltas
}

type mp4StscEntry struct {
	firstChunk      uint32
	samplesPerChunk uint32
}

func parseMP4Stsc(buf []byte) []mp4StscEntry {
	if len(buf) < 8 {
		return nil
	}
	count := bin.BigEndian.Uint32(buf[4:8])
	entries := make([]mp4StscEntry, 0, min(int(count), maxMP4Chapters))
	pos := 8
	for i := uint32(0); i < count && pos+12 <= len(buf) && len(entries) < maxMP4Chapters; i++ {
		entries = append(entries, mp4StscEntry{
			firstChunk:      bin.BigEndian.Uint32(buf[pos : pos+4]),
			samplesPerChunk: bin.BigEndian.Uint32(buf[pos+4 : pos+8]),
		})
		pos += 12
	}
	return entries
}

func parseMP4Stco(buf []byte) []int64 {
	if len(buf) < 8 {
		return nil
	}
	count := bin.BigEndian.Uint32(buf[4:8])
	out := make([]int64, 0, min(int(count), maxMP4Chapters))
	pos := 8
	for i := uint32(0); i < count && pos+4 <= len(buf) && len(out) < maxMP4Chapters; i++ {
		out = append(out, int64(bin.BigEndian.Uint32(buf[pos:pos+4])))
		pos += 4
	}
	return out
}

func parseMP4Co64(buf []byte) []int64 {
	if len(buf) < 8 {
		return nil
	}
	count := bin.BigEndian.Uint32(buf[4:8])
	out := make([]int64, 0, min(int(count), maxMP4Chapters))
	pos := 8
	for i := uint32(0); i < count && pos+8 <= len(buf) && len(out) < maxMP4Chapters; i++ {
		out = append(out, int64(bin.BigEndian.Uint64(buf[pos:pos+8])))
		pos += 8
	}
	return out
}

func parseMP4Stsz(buf []byte) (sizes []uint32, constSize uint32) {
	if len(buf) < 12 {
		return nil, 0
	}
	constSize = bin.BigEndian.Uint32(buf[4:8])
	if constSize > 0 {
		return nil, constSize
	}
	count := bin.BigEndian.Uint32(buf[8:12])
	sizes = make([]uint32, 0, min(int(count), maxMP4Chapters))
	pos := 12
	for i := uint32(0); i < count && pos+4 <= len(buf) && len(sizes) < maxMP4Chapters; i++ {
		sizes = append(sizes, bin.BigEndian.Uint32(buf[pos:pos+4]))
		pos += 4
	}
	return sizes, 0
}

func sniffImageCodec(head []byte, fallbackHint string) string {
	if len(head) >= 3 && head[0] == 0xFF && head[1] == 0xD8 && head[2] == 0xFF {
		return "mjpeg"
	}
	if len(head) >= 8 && string(head[:8]) == "\x89PNG\r\n\x1a\n" {
		return "png"
	}
	return fallbackHint
}
