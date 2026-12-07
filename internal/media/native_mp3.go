package media

import (
	"bytes"
	"cmp"
	"compress/zlib"
	bin "encoding/binary"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
)

const (
	mp3FormatName = "MP2/3 (MPEG audio layer 2/3)"
	mp3CodecName  = "mp3"
	mp3TimeBase   = "1/14112000"

	maxID3v2Size    = 32 << 20 // cap ID3v2 tag size at 32 MB
	maxMP3ScanBytes = 64 << 10 // scan up to 64 KB after ID3v2 for MPEG frame
	maxID3FrameRead = 16 << 20 // cap single metadata frame read
	maxMP3CoverSize = 32 << 20 // cap embedded cover extraction
)

// ID3v1 standard genre table (0..191).
var id3v1Genres = []string{
	"Blues", "Classic Rock", "Country", "Dance", "Disco", "Funk", "Grunge", "Hip-Hop",
	"Jazz", "Metal", "New Age", "Oldies", "Other", "Pop", "R&B", "Rap",
	"Reggae", "Rock", "Techno", "Industrial", "Alternative", "Ska", "Death Metal", "Pranks",
	"Soundtrack", "Euro-Techno", "Ambient", "Trip-Hop", "Vocal", "Jazz+Funk", "Fusion", "Trance",
	"Classical", "Instrumental", "Acid", "House", "Game", "Sound Clip", "Gospel", "Noise",
	"AlternRock", "Bass", "Soul", "Punk", "Space", "Meditative", "Instrumental Pop", "Instrumental Rock",
	"Ethnic", "Gothic", "Darkwave", "Techno-Industrial", "Electronic", "Pop-Folk", "Eurodance", "Dream",
	"Southern Rock", "Comedy", "Cult", "Gangsta", "Top 40", "Christian Rap", "Pop/Funk", "Jungle",
	"Native American", "Cabaret", "New Wave", "Psychedelic", "Rave", "Showtunes", "Trailer", "Lo-Fi",
	"Tribal", "Acid Punk", "Acid Jazz", "Polka", "Retro", "Musical", "Rock & Roll", "Hard Rock",
	"Folk", "Folk-Rock", "National Folk", "Swing", "Fast Fusion", "Bebob", "Latin", "Revival",
	"Celtic", "Bluegrass", "Avantgarde", "Gothic Rock", "Progressive Rock", "Psychedelic Rock", "Symphonic Rock", "Slow Rock",
	"Big Band", "Chorus", "Easy Listening", "Acoustic", "Humour", "Speech", "Chanson", "Opera",
	"Chamber Music", "Sonata", "Symphony", "Booty Bass", "Primus", "Porn Groove", "Satire", "Slow Jam",
	"Club", "Tango", "Samba", "Folklore", "Ballad", "Power Ballad", "Rhythmic Soul", "Freestyle",
	"Duet", "Punk Rock", "Drum Solo", "A capella", "Euro-House", "Dance Hall", "Goa", "Drum & Bass",
	"Club-House", "Hardcore", "Terror", "Indie", "BritPop", "Negerpunk", "Polsk Punk", "Beat",
	"Christian Gangsta Rap", "Heavy Metal", "Black Metal", "Crossover", "Contemporary Christian", "Christian Rock", "Merengue", "Salsa",
	"Thrash Metal", "Anime", "JPop", "Synthpop", "Abstract", "Art Rock", "Baroque", "Bhangra",
	"Big Beat", "Breakbeat", "Chillout", "Downtempo", "Dub", "EBM", "Eclectic", "Electro",
	"Electroclash", "Emo", "Experimental", "Garage", "Global", "IDM", "Illbient", "Industro-Goth",
	"Jam Band", "Krautrock", "Leftfield", "Lounge", "Math Rock", "New Romantic", "Nu-Breakz", "Post-Punk",
	"Post-Rock", "Psytrance", "Shoegaze", "Space Rock", "Trop Rock", "World Music", "Neoclassical", "Audiobook",
	"Audio Theatre", "Neue Deutsche Welle", "Podcast", "Indie Rock", "G-Funk", "Dubstep", "Garage Rock", "Psybient",
}

func probeMP3(f *os.File, size int64) (*AudioProbe, bool) {
	if f == nil || size < 16 {
		return nil, false
	}

	tags := make(map[string]string)
	var chapters []AudioChapter
	var coverCodec string

	audioStart, ok := parseID3v2ForProbe(f, size, tags, &chapters, &coverCodec)
	if !ok {
		return nil, false
	}
	if tdat, ok := tags["_tdat"]; ok {
		delete(tags, "_tdat")
		if date := tags["date"]; len(date) == 4 && len(tdat) == 4 {
			tags["date"] = date + "-" + tdat[2:4] + "-" + tdat[0:2]
		}
	}

	audioEnd := size
	if parseID3v1(f, size, tags) {
		audioEnd = size - 128
	}
	if audioEnd <= audioStart {
		return nil, false
	}

	frameInfo, ok := scanMP3AudioFrames(f, audioStart, audioEnd)
	if !ok || frameInfo.duration <= 0 {
		return nil, false
	}

	codec := mp3CodecName
	tb := mp3TimeBase
	ch := frameInfo.channels
	cl := frameInfo.channelLayout

	out := &AudioProbe{
		Format:        mp3FormatName,
		Duration:      frameInfo.duration,
		Codec:         &codec,
		TimeBase:      &tb,
		Channels:      &ch,
		ChannelLayout: &cl,
		Chapters:      make([]AudioChapter, 0, len(chapters)),
	}
	if frameInfo.bitRate > 0 {
		br := frameInfo.bitRate
		out.BitRate = &br
	}
	if coverCodec != "" {
		cc := coverCodec
		out.EmbeddedCoverArt = &cc
	}

	out.MetaTags = ParseMetaTags(tags)
	out.TrackNumFromMeta = LeadingNumber(out.MetaTags.Track)
	out.DiscNumFromMeta = LeadingNumber(out.MetaTags.Disc)

	if len(chapters) > 0 {
		slices.SortStableFunc(chapters, func(a, b AudioChapter) int { return cmp.Compare(a.Start, b.Start) })
		for i := range chapters {
			chapters[i].ID = int64(i)
		}
		out.Chapters = chapters
	}

	return out, true
}

func extractCoverMP3(f *os.File, size int64) (data []byte, codec string, ok bool) {
	if f == nil || size < 16 {
		return nil, "", false
	}
	hdr, hasID3, valid := readID3v2Header(f, size)
	if !valid || !hasID3 {
		return nil, "", false
	}

	if hdr.globalUnsync && hdr.verMajor < 4 {
		raw, rok := seekReadBounded(f, hdr.bodyStart, hdr.tagEnd, maxID3v2Size)
		if !rok {
			return nil, "", false
		}
		deunsynced := deunsync(raw)
		return findCoverInID3v2Slice(deunsynced, hdr.verMajor, hdr.extHeader)
	}

	pos, fok := skipID3v2ExtHeaderFile(f, hdr.bodyStart, hdr.tagEnd, hdr.verMajor, hdr.extHeader)
	if !fok {
		return nil, "", false
	}

	type coverCandidate struct {
		data  []byte
		codec string
	}
	var best *coverCandidate

	for pos < hdr.tagEnd {
		frameHdr, frameStart, frameEnd, cont := readID3v2FrameHeaderFile(f, pos, hdr.tagEnd, hdr.verMajor)
		if !cont {
			break
		}
		pos = frameEnd

		if frameHdr.id == "APIC" || frameHdr.id == "PIC" {
			payload, pok := readID3v2FramePayloadFile(f, frameStart, frameEnd, hdr.verMajor, frameHdr.flags, maxMP3CoverSize)
			if !pok {
				continue
			}
			imgData, imgCodec, isFront, iok := parseID3Picture(frameHdr.id == "PIC", payload)
			if !iok {
				continue
			}
			if isFront {
				return imgData, imgCodec, true
			}
			if best == nil {
				best = &coverCandidate{data: imgData, codec: imgCodec}
			}
		}
	}

	if best != nil {
		return best.data, best.codec, true
	}
	return nil, "", false
}

type id3v2Header struct {
	verMajor     byte
	flags        byte
	globalUnsync bool
	extHeader    bool
	bodyStart    int64
	tagEnd       int64
	audioStart   int64
}

func readID3v2Header(f *os.File, size int64) (id3v2Header, bool, bool) {
	var buf [10]byte
	if !seekReadExact(f, 0, buf[:]) {
		return id3v2Header{}, false, false
	}
	if buf[0] != 'I' || buf[1] != 'D' || buf[2] != '3' {
		return id3v2Header{}, false, true
	}
	verMajor := buf[3]
	verMinor := buf[4]
	if verMajor < 2 || verMajor > 4 || verMinor == 0xFF {
		return id3v2Header{}, true, false
	}
	tagSize, ok := decodeSyncsafe32(buf[6:10])
	if !ok || tagSize > maxID3v2Size {
		return id3v2Header{}, true, false
	}
	tagEnd := int64(10) + int64(tagSize)
	if tagEnd > size {
		return id3v2Header{}, true, false
	}
	audioStart := tagEnd
	flags := buf[5]
	if verMajor == 4 && flags&0x10 != 0 { // footer present
		audioStart += 10
		if audioStart > size {
			return id3v2Header{}, true, false
		}
	}
	return id3v2Header{
		verMajor:     verMajor,
		flags:        flags,
		globalUnsync: flags&0x80 != 0,
		extHeader:    verMajor >= 3 && flags&0x40 != 0,
		bodyStart:    10,
		tagEnd:       tagEnd,
		audioStart:   audioStart,
	}, true, true
}

func decodeSyncsafe32(b []byte) (uint32, bool) {
	if len(b) < 4 {
		return 0, false
	}
	if (b[0]|b[1]|b[2]|b[3])&0x80 != 0 {
		return 0, false
	}
	v := uint32(b[0])<<21 | uint32(b[1])<<14 | uint32(b[2])<<7 | uint32(b[3])
	return v, true
}

func parseID3v2ForProbe(f *os.File, size int64, tags map[string]string, chapters *[]AudioChapter, coverCodec *string) (int64, bool) {
	hdr, hasID3, valid := readID3v2Header(f, size)
	if !valid {
		return 0, false
	}
	if !hasID3 {
		return 0, true
	}

	if hdr.globalUnsync && hdr.verMajor < 4 {
		raw, ok := seekReadBounded(f, hdr.bodyStart, hdr.tagEnd, maxID3v2Size)
		if !ok {
			return 0, false
		}
		deunsynced := deunsync(raw)
		parseID3v2FramesSlice(deunsynced, hdr.verMajor, hdr.extHeader, tags, chapters, coverCodec)
		return hdr.audioStart, true
	}

	pos, ok := skipID3v2ExtHeaderFile(f, hdr.bodyStart, hdr.tagEnd, hdr.verMajor, hdr.extHeader)
	if !ok {
		return hdr.audioStart, true
	}

	for pos < hdr.tagEnd {
		frameHdr, frameStart, frameEnd, cont := readID3v2FrameHeaderFile(f, pos, hdr.tagEnd, hdr.verMajor)
		if !cont {
			break
		}
		pos = frameEnd

		if frameHdr.id == "APIC" || frameHdr.id == "PIC" {
			// Sniff cover codec from frame header + description + first 16 bytes without reading full image.
			peekEnd := min(frameEnd, frameStart+4096)
			payload, pok := readID3v2FramePayloadFile(f, frameStart, peekEnd, hdr.verMajor, frameHdr.flags, 4096)
			if !pok {
				continue
			}
			_, codec, isFront, iok := parseID3Picture(frameHdr.id == "PIC", payload)
			if iok && (isFront || *coverCodec == "") {
				*coverCodec = codec
			}
			continue
		}

		if !isWantedID3Frame(frameHdr.id) {
			continue
		}
		payload, pok := readID3v2FramePayloadFile(f, frameStart, frameEnd, hdr.verMajor, frameHdr.flags, maxID3FrameRead)
		if !pok {
			continue
		}
		applyID3v2Frame(frameHdr.id, payload, hdr.verMajor, tags, chapters)
	}

	return hdr.audioStart, true
}

type id3FrameHeader struct {
	id    string
	flags [2]byte
}

func skipID3v2ExtHeaderFile(f *os.File, start, end int64, verMajor byte, hasExt bool) (int64, bool) {
	if !hasExt {
		return start, true
	}
	if start+4 > end {
		return start, false
	}
	var buf [4]byte
	if !seekReadExact(f, start, buf[:]) {
		return start, false
	}
	if verMajor == 3 {
		extSize := bin.BigEndian.Uint32(buf[:])
		next := start + 4 + int64(extSize)
		if next > end {
			return start, false
		}
		return next, true
	}
	extSize, ok := decodeSyncsafe32(buf[:])
	if !ok || extSize < 6 || start+int64(extSize) > end {
		return start, false
	}
	return start + int64(extSize), true
}

func readID3v2FrameHeaderFile(f *os.File, pos, end int64, verMajor byte) (hdr id3FrameHeader, payloadStart, frameEnd int64, ok bool) {
	if verMajor == 2 {
		if pos+6 > end {
			return hdr, 0, 0, false
		}
		var b [6]byte
		if !seekReadExact(f, pos, b[:]) {
			return hdr, 0, 0, false
		}
		if b[0] == 0 || !isValidID3FrameID(b[0:3]) {
			return hdr, 0, 0, false
		}
		fsz := int64(b[3])<<16 | int64(b[4])<<8 | int64(b[5])
		if fsz <= 0 || pos+6+fsz > end {
			return hdr, 0, 0, false
		}
		hdr.id = string(b[0:3])
		return hdr, pos + 6, pos + 6 + fsz, true
	}

	if pos+10 > end {
		return hdr, 0, 0, false
	}
	var b [10]byte
	if !seekReadExact(f, pos, b[:]) {
		return hdr, 0, 0, false
	}
	if b[0] == 0 || !isValidID3FrameID(b[0:4]) {
		return hdr, 0, 0, false
	}
	var fsz int64
	if verMajor == 4 {
		sz, sok := decodeSyncsafe32(b[4:8])
		if !sok {
			return hdr, 0, 0, false
		}
		fsz = int64(sz)
	} else {
		fsz = int64(bin.BigEndian.Uint32(b[4:8]))
	}
	if fsz <= 0 || pos+10+fsz > end {
		return hdr, 0, 0, false
	}
	hdr.id = string(b[0:4])
	hdr.flags = [2]byte{b[8], b[9]}
	return hdr, pos + 10, pos + 10 + fsz, true
}

func isValidID3FrameID(id []byte) bool {
	for _, c := range id {
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func readID3v2FramePayloadFile(f *os.File, start, end int64, verMajor byte, flags [2]byte, limit int64) ([]byte, bool) {
	raw, ok := seekReadBounded(f, start, end, limit)
	if !ok {
		return nil, false
	}
	return unwrapID3FrameFlags(raw, verMajor, flags)
}

func unwrapID3FrameFlags(raw []byte, verMajor byte, flags [2]byte) ([]byte, bool) {
	if verMajor == 3 {
		f1 := flags[1]
		compressed := f1&0x80 != 0
		encrypted := f1&0x40 != 0
		grouping := f1&0x20 != 0
		if encrypted {
			return nil, false
		}
		if compressed {
			if len(raw) < 4 {
				return nil, false
			}
			raw = raw[4:]
			if grouping {
				if len(raw) < 1 {
					return nil, false
				}
				raw = raw[1:]
			}
			return inflateZlibBounded(raw, maxID3FrameRead)
		}
		if grouping {
			if len(raw) < 1 {
				return nil, false
			}
			raw = raw[1:]
		}
		return raw, true
	}
	if verMajor == 4 {
		f1 := flags[1]
		grouping := f1&0x40 != 0
		compressed := f1&0x08 != 0
		encrypted := f1&0x04 != 0
		unsync := f1&0x02 != 0
		dataLenInd := f1&0x01 != 0
		if encrypted {
			return nil, false
		}
		if grouping {
			if len(raw) < 1 {
				return nil, false
			}
			raw = raw[1:]
		}
		if dataLenInd {
			if len(raw) < 4 {
				return nil, false
			}
			raw = raw[4:]
		}
		if unsync {
			raw = deunsync(raw)
		}
		if compressed {
			return inflateZlibBounded(raw, maxID3FrameRead)
		}
	}
	return raw, true
}

func inflateZlibBounded(src []byte, limit int64) ([]byte, bool) {
	zr, err := zlib.NewReader(bytes.NewReader(src))
	if err != nil {
		return nil, false
	}
	defer zr.Close()
	out, err := io.ReadAll(io.LimitReader(zr, limit+1))
	if err != nil || int64(len(out)) > limit {
		return nil, false
	}
	return out, true
}

func deunsync(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		out = append(out, b[i])
		if b[i] == 0xFF && i+1 < len(b) && b[i+1] == 0x00 {
			i++
		}
	}
	return out
}

func parseID3v2FramesSlice(buf []byte, verMajor byte, hasExt bool, tags map[string]string, chapters *[]AudioChapter, coverCodec *string) {
	pos := 0
	if hasExt {
		if verMajor == 3 && len(buf) >= 4 {
			extSz := int(bin.BigEndian.Uint32(buf[0:4]))
			pos = 4 + extSz
		} else if verMajor == 4 && len(buf) >= 4 {
			if extSz, ok := decodeSyncsafe32(buf[0:4]); ok {
				pos = int(extSz)
			}
		}
	}
	for pos < len(buf) {
		id, flags, payload, next, ok := nextID3FrameSlice(buf, pos, verMajor)
		if !ok {
			break
		}
		pos = next
		unwrapped, uok := unwrapID3FrameFlags(payload, verMajor, flags)
		if !uok {
			continue
		}
		if id == "APIC" || id == "PIC" {
			if _, codec, isFront, iok := parseID3Picture(id == "PIC", unwrapped); iok && (isFront || *coverCodec == "") {
				*coverCodec = codec
			}
			continue
		}
		if isWantedID3Frame(id) {
			applyID3v2Frame(id, unwrapped, verMajor, tags, chapters)
		}
	}
}

func findCoverInID3v2Slice(buf []byte, verMajor byte, hasExt bool) ([]byte, string, bool) {
	pos := 0
	if hasExt {
		if verMajor == 3 && len(buf) >= 4 {
			extSz := int(bin.BigEndian.Uint32(buf[0:4]))
			pos = 4 + extSz
		} else if verMajor == 4 && len(buf) >= 4 {
			if extSz, ok := decodeSyncsafe32(buf[0:4]); ok {
				pos = int(extSz)
			}
		}
	}
	var fallbackData []byte
	var fallbackCodec string
	for pos < len(buf) {
		id, flags, payload, next, ok := nextID3FrameSlice(buf, pos, verMajor)
		if !ok {
			break
		}
		pos = next
		if id != "APIC" && id != "PIC" {
			continue
		}
		unwrapped, uok := unwrapID3FrameFlags(payload, verMajor, flags)
		if !uok {
			continue
		}
		imgData, imgCodec, isFront, iok := parseID3Picture(id == "PIC", unwrapped)
		if !iok {
			continue
		}
		if isFront {
			return imgData, imgCodec, true
		}
		if fallbackData == nil {
			fallbackData, fallbackCodec = imgData, imgCodec
		}
	}
	if fallbackData != nil {
		return fallbackData, fallbackCodec, true
	}
	return nil, "", false
}

func nextID3FrameSlice(buf []byte, pos int, verMajor byte) (id string, flags [2]byte, payload []byte, next int, ok bool) {
	if verMajor == 2 {
		if pos+6 > len(buf) || buf[pos] == 0 || !isValidID3FrameID(buf[pos:pos+3]) {
			return "", flags, nil, 0, false
		}
		fsz := int(buf[pos+3])<<16 | int(buf[pos+4])<<8 | int(buf[pos+5])
		if fsz <= 0 || pos+6+fsz > len(buf) {
			return "", flags, nil, 0, false
		}
		return string(buf[pos : pos+3]), flags, buf[pos+6 : pos+6+fsz], pos + 6 + fsz, true
	}
	if pos+10 > len(buf) || buf[pos] == 0 || !isValidID3FrameID(buf[pos:pos+4]) {
		return "", flags, nil, 0, false
	}
	var fsz int
	if verMajor == 4 {
		sz, sok := decodeSyncsafe32(buf[pos+4 : pos+8])
		if !sok {
			return "", flags, nil, 0, false
		}
		fsz = int(sz)
	} else {
		fsz = int(bin.BigEndian.Uint32(buf[pos+4 : pos+8]))
	}
	if fsz <= 0 || pos+10+fsz > len(buf) {
		return "", flags, nil, 0, false
	}
	flags = [2]byte{buf[pos+8], buf[pos+9]}
	return string(buf[pos : pos+4]), flags, buf[pos+10 : pos+10+fsz], pos + 10 + fsz, true
}

func isWantedID3Frame(id string) bool {
	if len(id) > 0 && id[0] == 'T' {
		return true
	}
	switch id {
	case "COMM", "COM", "CHAP", "MVNM", "MVIN", "GRP1":
		return true
	}
	return false
}

func applyID3v2Frame(id string, payload []byte, verMajor byte, tags map[string]string, chapters *[]AudioChapter) {
	switch id {
	case "TXXX", "TXX":
		if len(payload) < 2 {
			return
		}
		enc := payload[0]
		desc, valBytes := splitID3EncodedString(enc, payload[1:])
		desc = strings.TrimSpace(desc)
		val := strings.TrimSpace(decodeID3String(enc, valBytes))
		if desc != "" && val != "" {
			tags[desc] = val
		}
	case "COMM", "COM":
		if len(payload) < 5 {
			return
		}
		enc := payload[0]
		desc, textBytes := splitID3EncodedString(enc, payload[4:])
		text := strings.TrimSpace(decodeID3String(enc, textBytes))
		if text == "" {
			return
		}
		if desc == "" {
			tags["comment"] = text
		} else if tags["comment"] == "" && !strings.HasPrefix(desc, "iTun") {
			tags["comment"] = text
		}
	case "CHAP":
		if ch, ok := parseID3Chap(payload, verMajor); ok {
			*chapters = append(*chapters, ch)
		}
	default:
		if len(payload) < 2 {
			return
		}
		val := strings.TrimSpace(decodeID3String(payload[0], payload[1:]))
		if val == "" {
			return
		}
		if id == "TCON" || id == "TCO" {
			val = normalizeID3Genre(val)
		}
		if key := mapID3FrameKey(id); key != "" {
			tags[key] = val
		}
	}
}

func mapID3FrameKey(id string) string {
	switch id {
	case "TIT2", "TT2":
		return "title"
	case "TSOT":
		return "title-sort"
	case "TIT3", "TT3":
		return "subtitle"
	case "TRCK", "TRK":
		return "track"
	case "TPOS", "TPA":
		return "disc"
	case "TALB", "TAL":
		return "album"
	case "TSOA":
		return "album-sort"
	case "TPE1", "TP1":
		return "artist"
	case "TSOP":
		return "artist-sort"
	case "TPE2", "TP2":
		return "album_artist"
	case "TYER", "TYE", "TDRC":
		return "date"
	case "TDAT", "TDA":
		return "_tdat"
	case "TCOM", "TCM":
		return "composer"
	case "TPUB", "TPB":
		return "publisher"
	case "TCON", "TCO":
		return "genre"
	case "TSSE", "TSS":
		return "encoder"
	case "TENC", "TEN":
		return "encoded_by"
	case "TIT1", "TT1", "GRP1":
		return "grouping"
	case "TSRC":
		return "isrc"
	case "MVNM":
		return "mvnm"
	case "MVIN":
		return "mvin"
	case "TDOR", "TORY":
		return "originalyear"
	case "TLAN":
		return "language"
	default:
		return ""
	}
}

func normalizeID3Genre(s string) string {
	if strings.HasPrefix(s, "(") {
		if end := strings.IndexByte(s, ')'); end > 1 {
			if idx, err := strconv.Atoi(s[1:end]); err == nil && idx >= 0 && idx < len(id3v1Genres) {
				if rest := strings.TrimSpace(s[end+1:]); rest != "" {
					return rest
				}
				return id3v1Genres[idx]
			}
		}
	}
	if idx, err := strconv.Atoi(s); err == nil && idx >= 0 && idx < len(id3v1Genres) {
		return id3v1Genres[idx]
	}
	return s
}

func parseID3Chap(payload []byte, verMajor byte) (AudioChapter, bool) {
	nul := bytes.IndexByte(payload, 0)
	if nul < 0 || nul+1+16 > len(payload) {
		return AudioChapter{}, false
	}
	pos := nul + 1
	startMS := bin.BigEndian.Uint32(payload[pos : pos+4])
	endMS := bin.BigEndian.Uint32(payload[pos+4 : pos+8])
	pos += 16

	var title string
	subVer := verMajor
	if subVer < 3 {
		subVer = 3
	}
	for pos < len(payload) {
		id, flags, subPayload, next, ok := nextID3FrameSlice(payload, pos, subVer)
		if !ok {
			break
		}
		pos = next
		if id == "TIT2" {
			unwrapped, uok := unwrapID3FrameFlags(subPayload, subVer, flags)
			if uok && len(unwrapped) >= 2 {
				title = strings.TrimSpace(decodeID3String(unwrapped[0], unwrapped[1:]))
			}
			break
		}
	}

	return AudioChapter{
		Start: float64(startMS) / 1000.0,
		End:   float64(endMS) / 1000.0,
		Title: title,
	}, true
}

func parseID3Picture(isV22 bool, payload []byte) (imgData []byte, codec string, isFront, ok bool) {
	if isV22 {
		if len(payload) < 6 {
			return nil, "", false, false
		}
		enc := payload[0]
		imgFmt := strings.ToUpper(string(payload[1:4]))
		if imgFmt == "-->" {
			return nil, "", false, false
		}
		picType := payload[4]
		_, rest := splitID3EncodedString(enc, payload[5:])
		if len(rest) == 0 {
			return nil, "", false, false
		}
		var hint string
		switch imgFmt {
		case "JPG":
			hint = "mjpeg"
		case "PNG":
			hint = "png"
		}
		codec = sniffImageCodec(rest, hint)
		if codec == "" {
			return nil, "", false, false
		}
		return rest, codec, picType == 3, true
	}

	if len(payload) < 4 {
		return nil, "", false, false
	}
	enc := payload[0]
	mimeEnd := bytes.IndexByte(payload[1:], 0)
	if mimeEnd < 0 || 1+mimeEnd+2 > len(payload) {
		return nil, "", false, false
	}
	mime := strings.ToLower(string(payload[1 : 1+mimeEnd]))
	if mime == "-->" {
		return nil, "", false, false
	}
	picType := payload[1+mimeEnd+1]
	_, rest := splitID3EncodedString(enc, payload[1+mimeEnd+2:])
	if len(rest) == 0 {
		return nil, "", false, false
	}
	var hint string
	switch mime {
	case "image/jpeg", "image/jpg":
		hint = "mjpeg"
	case "image/png":
		hint = "png"
	}
	codec = sniffImageCodec(rest, hint)
	if codec == "" {
		return nil, "", false, false
	}
	return rest, codec, picType == 3, true
}

func splitID3EncodedString(enc byte, data []byte) (string, []byte) {
	switch enc {
	case 0, 3:
		idx := bytes.IndexByte(data, 0)
		if idx < 0 {
			return decodeID3String(enc, data), nil
		}
		return decodeID3String(enc, data[:idx]), data[idx+1:]
	case 1, 2:
		for i := 0; i+1 < len(data); i += 2 {
			if data[i] == 0 && data[i+1] == 0 {
				return decodeID3String(enc, data[:i]), data[i+2:]
			}
		}
		return decodeID3String(enc, data), nil
	default:
		return "", nil
	}
}

func decodeID3String(enc byte, data []byte) string {
	if len(data) == 0 {
		return ""
	}
	switch enc {
	case 0: // ISO-8859-1
		data = bytes.TrimRight(data, "\x00")
		runes := make([]rune, len(data))
		for i, b := range data {
			runes[i] = rune(b)
		}
		return string(runes)
	case 1: // UTF-16 with BOM
		if len(data) < 2 {
			return ""
		}
		littleEndian := true
		if data[0] == 0xFE && data[1] == 0xFF {
			littleEndian = false
			data = data[2:]
		} else if data[0] == 0xFF && data[1] == 0xFE {
			littleEndian = true
			data = data[2:]
		}
		if littleEndian {
			return decodeUTF16LE(data)
		}
		return decodeUTF16BE(data)
	case 2: // UTF-16BE without BOM
		return decodeUTF16BE(data)
	case 3: // UTF-8
		return string(bytes.TrimRight(data, "\x00"))
	default:
		return ""
	}
}

func parseID3v1(f *os.File, size int64, tags map[string]string) bool {
	if size < 128 {
		return false
	}
	var buf [128]byte
	if !seekReadExact(f, size-128, buf[:]) {
		return false
	}
	if string(buf[0:3]) != "TAG" {
		return false
	}
	setIfMissing := func(key, val string) {
		if val == "" {
			return
		}
		if _, exists := tags[key]; !exists {
			tags[key] = val
		}
	}
	trimLatin1 := func(b []byte) string {
		return strings.TrimSpace(decodeID3String(0, b))
	}

	setIfMissing("title", trimLatin1(buf[3:33]))
	setIfMissing("artist", trimLatin1(buf[33:63]))
	setIfMissing("album", trimLatin1(buf[63:93]))
	setIfMissing("date", trimLatin1(buf[93:97]))
	if buf[125] == 0 && buf[126] != 0 {
		setIfMissing("comment", trimLatin1(buf[97:125]))
		setIfMissing("track", strconv.Itoa(int(buf[126])))
	} else {
		setIfMissing("comment", trimLatin1(buf[97:127]))
	}
	if int(buf[127]) < len(id3v1Genres) {
		setIfMissing("genre", id3v1Genres[buf[127]])
	}
	return true
}

type mp3FrameHeader struct {
	version         int // 1=MPEG1, 2=MPEG2, 3=MPEG2.5
	layer           int // 3=LayerI, 2=LayerII, 1=LayerIII
	bitrate         int64
	sampleRate      int
	samplesPerFrame int
	frameSize       int
	channels        int64
	channelLayout   string
	mono            bool
}

var (
	mp3SampleRates = [4][3]int{
		// MPEG1, MPEG2, MPEG2.5 -> indexed by [version-1][srIdx]
		{44100, 48000, 32000},
		{22050, 24000, 16000},
		{11025, 12000, 8000},
	}
	mp3BitratesMPEG1L3 = [16]int64{
		0, 32000, 40000, 48000, 56000, 64000, 80000, 96000,
		112000, 128000, 160000, 192000, 224000, 256000, 320000, 0,
	}
	mp3BitratesMPEG2L3 = [16]int64{
		0, 8000, 16000, 24000, 32000, 40000, 48000, 56000,
		64000, 80000, 96000, 112000, 128000, 144000, 160000, 0,
	}
)

func parseMPEGFrameHeader(h []byte) (mp3FrameHeader, bool) {
	if len(h) < 4 {
		return mp3FrameHeader{}, false
	}
	if h[0] != 0xFF || (h[1]&0xE0) != 0xE0 {
		return mp3FrameHeader{}, false
	}

	verBits := (h[1] >> 3) & 0x03
	var version int
	switch verBits {
	case 3:
		version = 1 // MPEG 1
	case 2:
		version = 2 // MPEG 2
	case 0:
		version = 3 // MPEG 2.5
	default:
		return mp3FrameHeader{}, false
	}

	layer := int((h[1] >> 1) & 0x03)
	if layer != 1 { // Layer III only
		return mp3FrameHeader{}, false
	}

	brIdx := (h[2] >> 4) & 0x0F
	srIdx := (h[2] >> 2) & 0x03
	if brIdx == 0 || brIdx == 15 || srIdx == 3 {
		return mp3FrameHeader{}, false
	}

	var bitrate int64
	var samplesPerFrame int
	var coef int
	if version == 1 {
		bitrate = mp3BitratesMPEG1L3[brIdx]
		samplesPerFrame = 1152
		coef = 144
	} else {
		bitrate = mp3BitratesMPEG2L3[brIdx]
		samplesPerFrame = 576
		coef = 72
	}
	sampleRate := mp3SampleRates[version-1][srIdx]
	padding := int((h[2] >> 1) & 0x01)
	frameSize := (coef * int(bitrate) / sampleRate) + padding
	if frameSize < 4 {
		return mp3FrameHeader{}, false
	}

	chMode := (h[3] >> 6) & 0x03
	var channels int64 = 2
	layout := "stereo"
	mono := false
	if chMode == 3 {
		channels = 1
		layout = "mono"
		mono = true
	}

	return mp3FrameHeader{
		version:         version,
		layer:           layer,
		bitrate:         bitrate,
		sampleRate:      sampleRate,
		samplesPerFrame: samplesPerFrame,
		frameSize:       frameSize,
		channels:        channels,
		channelLayout:   layout,
		mono:            mono,
	}, true
}

type mp3AudioInfo struct {
	duration      float64
	bitRate       int64
	channels      int64
	channelLayout string
}

func scanMP3AudioFrames(f *os.File, audioStart, audioEnd int64) (mp3AudioInfo, bool) {
	scanLen := min(int64(maxMP3ScanBytes), audioEnd-audioStart)
	if scanLen < 4 {
		return mp3AudioInfo{}, false
	}
	buf := make([]byte, int(scanLen))
	if !seekReadExact(f, audioStart, buf) {
		return mp3AudioInfo{}, false
	}

	for i := 0; i+4 <= len(buf); i++ {
		hdr, ok := parseMPEGFrameHeader(buf[i : i+4])
		if !ok {
			continue
		}
		framePos := audioStart + int64(i)
		if framePos+int64(hdr.frameSize) > audioEnd {
			continue
		}

		// Read first full frame (usually <= 1441 bytes) to inspect Xing/Info/VBRI.
		frameBuf := make([]byte, hdr.frameSize)
		if !seekReadExact(f, framePos, frameBuf) {
			return mp3AudioInfo{}, false
		}

		if info, hasVBR := parseMP3VBRHeader(f, frameBuf, hdr, framePos, audioEnd); hasVBR {
			return info, true
		}

		// No Xing/Info/VBRI: check up to 3 subsequent frames for constant bitrate.
		nextPos := framePos + int64(hdr.frameSize)
		matchedAll := true
		for k := 0; k < 3 && nextPos+4 <= audioEnd; k++ {
			var nh [4]byte
			if !seekReadExact(f, nextPos, nh[:]) {
				matchedAll = false
				break
			}
			nextHdr, nok := parseMPEGFrameHeader(nh[:])
			if !nok || nextHdr.version != hdr.version || nextHdr.sampleRate != hdr.sampleRate {
				matchedAll = false
				break
			}
			if nextHdr.bitrate != hdr.bitrate {
				// Headerless VBR: fall back to ffprobe for accurate duration.
				return mp3AudioInfo{}, false
			}
			nextPos += int64(nextHdr.frameSize)
		}

		if !matchedAll {
			// False sync byte inside non-MPEG data; continue scanning.
			continue
		}

		audioBytes := audioEnd - framePos
		duration := float64(audioBytes) * 8.0 / float64(hdr.bitrate)
		return mp3AudioInfo{
			duration:      duration,
			bitRate:       hdr.bitrate,
			channels:      hdr.channels,
			channelLayout: hdr.channelLayout,
		}, true
	}

	return mp3AudioInfo{}, false
}

func parseMP3VBRHeader(f *os.File, frame []byte, hdr mp3FrameHeader, framePos, audioEnd int64) (mp3AudioInfo, bool) {
	xingOff := 4 + 32
	if hdr.version == 1 {
		if hdr.mono {
			xingOff = 4 + 17
		}
	} else {
		if hdr.mono {
			xingOff = 4 + 9
		} else {
			xingOff = 4 + 17
		}
	}

	if xingOff+12 <= len(frame) {
		tag := string(frame[xingOff : xingOff+4])
		if tag == "Xing" || tag == "Info" {
			flags := bin.BigEndian.Uint32(frame[xingOff+4 : xingOff+8])
			pos := xingOff + 8
			if flags&0x01 != 0 && pos+4 <= len(frame) {
				totalFrames := bin.BigEndian.Uint32(frame[pos : pos+4])
				pos += 4
				if totalFrames > 0 {
					var xingBytes int64
					if flags&0x02 != 0 && pos+4 <= len(frame) {
						xingBytes = int64(bin.BigEndian.Uint32(frame[pos : pos+4]))
						pos += 4
					}
					if flags&0x04 != 0 && pos+100 <= len(frame) {
						pos += 100 // TOC
					}
					if flags&0x08 != 0 && pos+4 <= len(frame) {
						pos += 4 // VBR scale / quality
					}
					totalSamples := int64(totalFrames) * int64(hdr.samplesPerFrame)
					// Check for LAME/Lavf/Lavc info tag (encoder delay + padding at +21..+23).
					if pos+24 <= len(frame) && isASCIIPrintable(frame[pos:pos+4]) {
						packed := uint32(frame[pos+21])<<16 | uint32(frame[pos+22])<<8 | uint32(frame[pos+23])
						encDelay := int64(packed >> 12)
						encPad := int64(packed & 0xFFF)
						if trimmed := totalSamples - encDelay - encPad; trimmed > 0 {
							totalSamples = trimmed
						}
					}
					duration := float64(totalSamples) / float64(hdr.sampleRate)
					bitRate := hdr.bitrate
					if tag == "Info" {
						// LAME writes the Info header frame at a fixed bitrate (often 56 kbps)
						// independent of the audio frames; read the first audio frame's bitrate.
						var nh [4]byte
						if nextPos := framePos + int64(hdr.frameSize); nextPos+4 <= audioEnd && seekReadExact(f, nextPos, nh[:]) {
							if nextHdr, nok := parseMPEGFrameHeader(nh[:]); nok && nextHdr.bitrate > 0 {
								bitRate = nextHdr.bitrate
							}
						}
					} else {
						totalBytes := audioEnd - framePos
						if xingBytes > 0 {
							totalBytes = xingBytes
						}
						bitRate = int64(math.Round(float64(totalBytes) * 8.0 / duration))
					}
					return mp3AudioInfo{
						duration:      duration,
						bitRate:       bitRate,
						channels:      hdr.channels,
						channelLayout: hdr.channelLayout,
					}, true
				}
			}
		}
	}

	const vbriOff = 4 + 32
	if vbriOff+26 <= len(frame) && string(frame[vbriOff:vbriOff+4]) == "VBRI" {
		vbriBytes := bin.BigEndian.Uint32(frame[vbriOff+10 : vbriOff+14])
		vbriFrames := bin.BigEndian.Uint32(frame[vbriOff+14 : vbriOff+18])
		if vbriFrames > 0 {
			duration := float64(vbriFrames) * float64(hdr.samplesPerFrame) / float64(hdr.sampleRate)
			totalBytes := audioEnd - framePos
			if vbriBytes > 0 {
				totalBytes = int64(vbriBytes)
			}
			return mp3AudioInfo{
				duration:      duration,
				bitRate:       int64(math.Round(float64(totalBytes) * 8.0 / duration)),
				channels:      hdr.channels,
				channelLayout: hdr.channelLayout,
			}, true
		}
	}

	return mp3AudioInfo{}, false
}

func isASCIIPrintable(b []byte) bool {
	for _, c := range b {
		if c < 0x20 || c > 0x7E {
			return false
		}
	}
	return len(b) > 0
}
