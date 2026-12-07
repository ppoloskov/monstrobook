package media

import (
	"bytes"
	"encoding/base64"
	bin "encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
)

const (
	// maxOggHeaderBytes bounds multi-page Ogg header packet reassembly (e.g.
	// Vorbis/Opus comments containing base64 METADATA_BLOCK_PICTURE).
	maxOggHeaderBytes = 32 << 20

	// maxCoverBytes bounds a single embedded cover image allocation.
	maxCoverBytes = 32 << 20

	// oggTailScanBytes is the trailing window scanned for the final Ogg page.
	// An Ogg page is at most 65,307 bytes, so 64 KiB always contains at least
	// the final complete page when the file ends normally.
	oggTailScanBytes = 65536
)

const (
	flacBlockStreamInfo    = 0
	flacBlockVorbisComment = 4
	flacBlockPicture       = 6
	flacBlockInvalid       = 127
)

// probeFLAC probes a FLAC file using bounded seeks and reads without loading the
// file into memory.
func probeFLAC(f *os.File, size int64) (*AudioProbe, bool) {
	if f == nil || size < 42 {
		return nil, false
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, false
	}

	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil || string(magic[:]) != "fLaC" {
		return nil, false
	}

	var (
		offset        int64 = 4
		hasStreamInfo bool
		hasComments   bool
		sampleRate    uint32
		channels      int
		totalSamples  uint64
		comments      vorbisCommentData
		embeddedCover *string
	)

	for offset+4 <= size {
		var hdr [4]byte
		if _, err := io.ReadFull(f, hdr[:]); err != nil {
			return nil, false
		}
		offset += 4

		isLast := hdr[0]&0x80 != 0
		blockType := hdr[0] & 0x7F
		blockLen := uint32(hdr[1])<<16 | uint32(hdr[2])<<8 | uint32(hdr[3])

		if blockType == flacBlockInvalid || int64(blockLen) > size-offset {
			return nil, false
		}
		blockEnd := offset + int64(blockLen)

		switch blockType {
		case flacBlockStreamInfo:
			if hasStreamInfo || blockLen < 34 {
				return nil, false
			}
			var si [34]byte
			if _, err := io.ReadFull(f, si[:]); err != nil {
				return nil, false
			}
			sampleRate = uint32(si[10])<<12 | uint32(si[11])<<4 | uint32(si[12])>>4
			channels = int((si[12]>>1)&0x07) + 1
			totalSamples = uint64(si[13]&0x0F)<<32 |
				uint64(si[14])<<24 |
				uint64(si[15])<<16 |
				uint64(si[16])<<8 |
				uint64(si[17])
			if sampleRate == 0 || channels == 0 || totalSamples == 0 {
				return nil, false
			}
			hasStreamInfo = true
			if blockLen > 34 {
				if _, err := f.Seek(blockEnd, io.SeekStart); err != nil {
					return nil, false
				}
			}

		case flacBlockVorbisComment:
			if !hasStreamInfo {
				return nil, false
			}
			if !hasComments {
				buf := make([]byte, blockLen)
				if _, err := io.ReadFull(f, buf); err != nil {
					return nil, false
				}
				comments = parseVorbisComments(buf, false)
				hasComments = true
			} else if _, err := f.Seek(blockEnd, io.SeekStart); err != nil {
				return nil, false
			}

		case flacBlockPicture:
			if !hasStreamInfo {
				return nil, false
			}
			if embeddedCover == nil {
				_, codec, ok, err := readFLACPictureFromFile(f, blockLen, false)
				if err != nil {
					return nil, false
				}
				if ok {
					embeddedCover = &codec
				}
			}
			if _, err := f.Seek(blockEnd, io.SeekStart); err != nil {
				return nil, false
			}

		default:
			if !hasStreamInfo {
				return nil, false
			}
			if _, err := f.Seek(blockEnd, io.SeekStart); err != nil {
				return nil, false
			}
		}

		offset = blockEnd
		if isLast {
			break
		}
	}

	if !hasStreamInfo {
		return nil, false
	}

	duration := float64(totalSamples) / float64(sampleRate)
	if duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) {
		return nil, false
	}

	codec := "flac"
	timeBase := fmt.Sprintf("1/%d", sampleRate)
	ch := int64(channels)
	metaTags := ParseMetaTags(comments.tags)

	out := &AudioProbe{
		Format:           "raw FLAC",
		Duration:         duration,
		Codec:            &codec,
		TimeBase:         &timeBase,
		Channels:         &ch,
		ChannelLayout:    channelLayout(channels),
		EmbeddedCoverArt: embeddedCover,
		Chapters:         buildChapters(comments.chapterStarts, comments.chapterNames, duration),
		MetaTags:         metaTags,
		TrackNumFromMeta: LeadingNumber(metaTags.Track),
		DiscNumFromMeta:  LeadingNumber(metaTags.Disc),
	}
	if rate := int64(float64(size*8) / duration); rate > 0 {
		out.BitRate = &rate
	}
	return out, true
}

// extractCoverFLAC extracts the first embedded cover image from a FLAC file's
// PICTURE metadata block using bounded seeks and reads.
func extractCoverFLAC(f *os.File, size int64) (data []byte, codec string, ok bool) {
	if f == nil || size < 8 {
		return nil, "", false
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, "", false
	}

	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil || string(magic[:]) != "fLaC" {
		return nil, "", false
	}

	var offset int64 = 4
	for offset+4 <= size {
		var hdr [4]byte
		if _, err := io.ReadFull(f, hdr[:]); err != nil {
			return nil, "", false
		}
		offset += 4

		isLast := hdr[0]&0x80 != 0
		blockType := hdr[0] & 0x7F
		blockLen := uint32(hdr[1])<<16 | uint32(hdr[2])<<8 | uint32(hdr[3])

		if blockType == flacBlockInvalid || int64(blockLen) > size-offset {
			return nil, "", false
		}
		blockEnd := offset + int64(blockLen)

		if blockType == flacBlockPicture {
			picData, picCodec, found, err := readFLACPictureFromFile(f, blockLen, true)
			if err != nil {
				return nil, "", false
			}
			if found {
				return picData, picCodec, true
			}
		}

		if _, err := f.Seek(blockEnd, io.SeekStart); err != nil {
			return nil, "", false
		}
		offset = blockEnd
		if isLast {
			break
		}
	}
	return nil, "", false
}

// readFLACPictureFromFile parses a FLAC PICTURE block from f at the current
// offset. When extractData is false, it reads at most 16 bytes of image data to
// sniff the format and avoids allocating the image payload.
func readFLACPictureFromFile(f *os.File, blockLen uint32, extractData bool) (data []byte, codec string, ok bool, err error) {
	rem := int64(blockLen)
	if rem < 8 {
		return nil, "", false, nil
	}

	var hdr [8]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return nil, "", false, err
	}
	rem -= 8

	mimeLen := bin.BigEndian.Uint32(hdr[4:8])
	if int64(mimeLen) > rem || mimeLen > 4096 {
		return nil, "", false, nil
	}
	var mime string
	if mimeLen > 0 {
		mimeBuf := make([]byte, mimeLen)
		if _, err := io.ReadFull(f, mimeBuf); err != nil {
			return nil, "", false, err
		}
		mime = string(mimeBuf)
		rem -= int64(mimeLen)
	}

	if rem < 4 {
		return nil, "", false, nil
	}
	var descLenBuf [4]byte
	if _, err := io.ReadFull(f, descLenBuf[:]); err != nil {
		return nil, "", false, err
	}
	rem -= 4
	descLen := bin.BigEndian.Uint32(descLenBuf[:])
	if int64(descLen) > rem {
		return nil, "", false, nil
	}
	if descLen > 0 {
		if _, err := f.Seek(int64(descLen), io.SeekCurrent); err != nil {
			return nil, "", false, err
		}
		rem -= int64(descLen)
	}

	if rem < 20 {
		return nil, "", false, nil
	}
	var dims [20]byte
	if _, err := io.ReadFull(f, dims[:]); err != nil {
		return nil, "", false, err
	}
	rem -= 20

	dataLen := bin.BigEndian.Uint32(dims[16:20])
	if dataLen == 0 || int64(dataLen) > rem || int64(dataLen) > maxCoverBytes {
		return nil, "", false, nil
	}
	if strings.TrimSpace(mime) == "-->" {
		return nil, "", false, nil
	}

	if !extractData {
		var sniff [16]byte
		n := min(int(dataLen), len(sniff))
		if _, err := io.ReadFull(f, sniff[:n]); err != nil {
			return nil, "", false, err
		}
		codec = detectImageCodec(mime, sniff[:n])
		return nil, codec, codec != "", nil
	}

	pic := make([]byte, dataLen)
	if _, err := io.ReadFull(f, pic); err != nil {
		return nil, "", false, err
	}
	codec = detectImageCodec(mime, pic)
	if codec == "" {
		return nil, "", false, nil
	}
	return pic, codec, true, nil
}

// parseFLACPictureBytes parses an in-memory FLAC PICTURE payload (such as a
// base64-decoded METADATA_BLOCK_PICTURE Vorbis comment).
func parseFLACPictureBytes(raw []byte, extractData bool) (data []byte, codec string, ok bool) {
	if len(raw) < 8 {
		return nil, "", false
	}
	pos := 4 // skip pictureType
	mimeLen := bin.BigEndian.Uint32(raw[pos : pos+4])
	pos += 4
	if int(mimeLen) > len(raw)-pos || mimeLen > 4096 {
		return nil, "", false
	}
	mime := string(raw[pos : pos+int(mimeLen)])
	pos += int(mimeLen)

	if len(raw)-pos < 4 {
		return nil, "", false
	}
	descLen := bin.BigEndian.Uint32(raw[pos : pos+4])
	pos += 4
	if int64(descLen) > int64(len(raw)-pos) {
		return nil, "", false
	}
	pos += int(descLen)

	if len(raw)-pos < 20 {
		return nil, "", false
	}
	dataLen := bin.BigEndian.Uint32(raw[pos+16 : pos+20])
	pos += 20

	if dataLen == 0 || int64(dataLen) > int64(len(raw)-pos) || int64(dataLen) > maxCoverBytes {
		return nil, "", false
	}
	if strings.TrimSpace(mime) == "-->" {
		return nil, "", false
	}

	img := raw[pos : pos+int(dataLen)]
	codec = detectImageCodec(mime, img)
	if codec == "" {
		return nil, "", false
	}
	if !extractData {
		return nil, codec, true
	}
	out := make([]byte, len(img))
	copy(out, img)
	return out, codec, true
}

type oggHeaders struct {
	codec          string
	serial         uint32
	channels       int
	sampleRate     uint32
	preSkip        uint16
	nominalBitrate int32
	commentPayload []byte
}

// probeOgg probes an Ogg Opus or Ogg Vorbis file using bounded header reads
// and a single tail seek to compute exact duration.
func probeOgg(f *os.File, size int64) (*AudioProbe, bool) {
	hdrs, ok := readOggHeaders(f, size)
	if !ok {
		return nil, false
	}

	granule, ok := lastOggGranule(f, size, hdrs.serial)
	if !ok {
		return nil, false
	}

	var duration float64
	switch hdrs.codec {
	case "opus":
		if granule <= int64(hdrs.preSkip) {
			return nil, false
		}
		duration = float64(granule-int64(hdrs.preSkip)) / 48000.0
	case "vorbis":
		if granule <= 0 || hdrs.sampleRate == 0 {
			return nil, false
		}
		duration = float64(granule) / float64(hdrs.sampleRate)
	default:
		return nil, false
	}
	if duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) {
		return nil, false
	}

	comments := parseVorbisComments(hdrs.commentPayload, false)

	codec := hdrs.codec
	timeBase := fmt.Sprintf("1/%d", hdrs.sampleRate)
	ch := int64(hdrs.channels)
	metaTags := ParseMetaTags(comments.tags)

	out := &AudioProbe{
		Format:           "Ogg",
		Duration:         duration,
		Codec:            &codec,
		TimeBase:         &timeBase,
		Channels:         &ch,
		ChannelLayout:    channelLayout(hdrs.channels),
		Chapters:         buildChapters(comments.chapterStarts, comments.chapterNames, duration),
		MetaTags:         metaTags,
		TrackNumFromMeta: LeadingNumber(metaTags.Track),
		DiscNumFromMeta:  LeadingNumber(metaTags.Disc),
	}
	if comments.coverCodec != "" {
		c := comments.coverCodec
		out.EmbeddedCoverArt = &c
	}
	if lang := tagLookup(comments.tags, "language"); lang != "" {
		out.Language = &lang
	}

	if hdrs.codec == "vorbis" && hdrs.nominalBitrate > 0 {
		rate := int64(hdrs.nominalBitrate)
		out.BitRate = &rate
	} else if rate := int64(float64(size*8) / duration); rate > 0 {
		out.BitRate = &rate
	}
	return out, true
}

// extractCoverOgg extracts the first embedded cover image from an Ogg Opus or
// Ogg Vorbis file's METADATA_BLOCK_PICTURE Vorbis comment.
func extractCoverOgg(f *os.File, size int64) (data []byte, codec string, ok bool) {
	hdrs, ok := readOggHeaders(f, size)
	if !ok {
		return nil, "", false
	}
	comments := parseVorbisComments(hdrs.commentPayload, true)
	if comments.coverCodec == "" || len(comments.coverData) == 0 {
		return nil, "", false
	}
	return comments.coverData, comments.coverCodec, true
}

// readOggHeaders reads from the start of f (bounded to maxOggHeaderBytes) to
// identify an Opus or Vorbis stream and reassemble its comment header packet.
func readOggHeaders(f *os.File, size int64) (oggHeaders, bool) {
	if f == nil || size < 27 {
		return oggHeaders{}, false
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return oggHeaders{}, false
	}

	var (
		out         oggHeaders
		foundStream bool
		bytesRead   int64
		packetBuf   []byte
		pageBuf     []byte
		packetIndex int
	)

	budget := min(size, int64(maxOggHeaderBytes))

	for bytesRead+27 <= budget {
		var hdr [27]byte
		if _, err := io.ReadFull(f, hdr[:]); err != nil {
			return oggHeaders{}, false
		}
		bytesRead += 27

		if string(hdr[0:4]) != "OggS" || hdr[4] != 0 {
			return oggHeaders{}, false
		}
		headerType := hdr[5]
		if headerType&^0x07 != 0 {
			return oggHeaders{}, false
		}
		serial := bin.LittleEndian.Uint32(hdr[14:18])
		nseg := int(hdr[26])
		if bytesRead+int64(nseg) > budget {
			return oggHeaders{}, false
		}

		var segTable [255]byte
		if nseg > 0 {
			if _, err := io.ReadFull(f, segTable[:nseg]); err != nil {
				return oggHeaders{}, false
			}
			bytesRead += int64(nseg)
		}

		payloadLen := 0
		for _, s := range segTable[:nseg] {
			payloadLen += int(s)
		}
		if bytesRead+int64(payloadLen) > budget {
			return oggHeaders{}, false
		}

		// Before the audio stream is found, inspect BOS pages only.
		if !foundStream {
			if headerType&0x02 == 0 {
				return oggHeaders{}, false
			}
			if cap(pageBuf) < payloadLen {
				pageBuf = make([]byte, payloadLen)
			} else {
				pageBuf = pageBuf[:payloadLen]
			}
			if _, err := io.ReadFull(f, pageBuf); err != nil {
				return oggHeaders{}, false
			}
			bytesRead += int64(payloadLen)

			if parsed, ok := parseOggIdentPacket(pageBuf, serial); ok {
				out = parsed
				foundStream = true
				packetIndex = 1
			}
			continue
		}

		// Skip pages belonging to other multiplexed streams without reading payload.
		if serial != out.serial {
			if payloadLen > 0 {
				if _, err := f.Seek(int64(payloadLen), io.SeekCurrent); err != nil {
					return oggHeaders{}, false
				}
				bytesRead += int64(payloadLen)
			}
			continue
		}

		if cap(pageBuf) < payloadLen {
			pageBuf = make([]byte, payloadLen)
		} else {
			pageBuf = pageBuf[:payloadLen]
		}
		if _, err := io.ReadFull(f, pageBuf); err != nil {
			return oggHeaders{}, false
		}
		bytesRead += int64(payloadLen)

		pos := 0
		for _, seg := range segTable[:nseg] {
			segLen := int(seg)
			if pos+segLen > len(pageBuf) {
				return oggHeaders{}, false
			}
			if len(packetBuf)+segLen > maxOggHeaderBytes {
				return oggHeaders{}, false
			}
			packetBuf = append(packetBuf, pageBuf[pos:pos+segLen]...)
			pos += segLen

			if seg < 255 {
				if packetIndex == 1 {
					magic, ok := oggCommentMagic(out.codec)
					if !ok || !bytes.HasPrefix(packetBuf, magic) {
						return oggHeaders{}, false
					}
					out.commentPayload = packetBuf[len(magic):]
					return out, true
				}
				packetBuf = packetBuf[:0]
				packetIndex++
			}
		}
	}

	return oggHeaders{}, false
}

func parseOggIdentPacket(pkt []byte, serial uint32) (oggHeaders, bool) {
	if bytes.HasPrefix(pkt, []byte("OpusHead")) && len(pkt) >= 19 {
		ver := pkt[8]
		channels := int(pkt[9])
		if ver == 0 || ver > 15 || channels == 0 {
			return oggHeaders{}, false
		}
		return oggHeaders{
			codec:      "opus",
			serial:     serial,
			channels:   channels,
			sampleRate: 48000,
			preSkip:    bin.LittleEndian.Uint16(pkt[10:12]),
		}, true
	}

	if bytes.HasPrefix(pkt, []byte("\x01vorbis")) && len(pkt) >= 30 {
		vorbisVer := bin.LittleEndian.Uint32(pkt[7:11])
		channels := int(pkt[11])
		sampleRate := bin.LittleEndian.Uint32(pkt[12:16])
		nominalBitrate := int32(bin.LittleEndian.Uint32(pkt[20:24]))
		framing := pkt[29] & 1
		if vorbisVer != 0 || channels == 0 || sampleRate == 0 || framing == 0 {
			return oggHeaders{}, false
		}
		return oggHeaders{
			codec:          "vorbis",
			serial:         serial,
			channels:       channels,
			sampleRate:     sampleRate,
			nominalBitrate: nominalBitrate,
		}, true
	}

	return oggHeaders{}, false
}

func oggCommentMagic(codec string) ([]byte, bool) {
	switch codec {
	case "opus":
		return []byte("OpusTags"), true
	case "vorbis":
		return []byte("\x03vorbis"), true
	default:
		return nil, false
	}
}

// lastOggGranule seeks to the last 64 KiB of f and returns the granule position
// of the last valid Ogg page belonging to serial with granule != -1.
func lastOggGranule(f *os.File, size int64, serial uint32) (int64, bool) {
	tailStart := max(int64(0), size-oggTailScanBytes)
	if _, err := f.Seek(tailStart, io.SeekStart); err != nil {
		return 0, false
	}
	tail := make([]byte, size-tailStart)
	if _, err := io.ReadFull(f, tail); err != nil {
		return 0, false
	}

	end := len(tail)
	for end >= 27 {
		idx := bytes.LastIndex(tail[:end], []byte("OggS"))
		if idx < 0 {
			break
		}
		if idx+27 <= len(tail) && tail[idx+4] == 0 && tail[idx+5]&^0x07 == 0 {
			nseg := int(tail[idx+26])
			if idx+27+nseg <= len(tail) {
				payloadLen := 0
				for _, s := range tail[idx+27 : idx+27+nseg] {
					payloadLen += int(s)
				}
				if idx+27+nseg+payloadLen <= len(tail) {
					pageSerial := bin.LittleEndian.Uint32(tail[idx+14 : idx+18])
					if pageSerial == serial {
						granule := int64(bin.LittleEndian.Uint64(tail[idx+6 : idx+14]))
						if granule != -1 {
							return granule, true
						}
					}
				}
			}
		}
		end = idx + 3
	}
	return 0, false
}

type vorbisCommentData struct {
	tags          map[string]string
	chapterStarts map[string]float64
	chapterNames  map[string]string
	coverCodec    string
	coverData     []byte
}

// parseVorbisComments parses a VorbisComment payload (without framing magic).
// When extractCover is true, only cover extraction is needed, though tags and
// chapters are still cheap to skip or collect; extractCover controls whether
// raw picture bytes are retained.
func parseVorbisComments(data []byte, extractCover bool) vorbisCommentData {
	out := vorbisCommentData{
		tags:          make(map[string]string),
		chapterStarts: make(map[string]float64),
		chapterNames:  make(map[string]string),
	}
	if len(data) < 8 {
		return out
	}

	pos := 0
	vendorLen := bin.LittleEndian.Uint32(data[pos : pos+4])
	pos += 4
	if int64(vendorLen) > int64(len(data)-pos) {
		return out
	}
	pos += int(vendorLen)

	if len(data)-pos < 4 {
		return out
	}
	count := bin.LittleEndian.Uint32(data[pos : pos+4])
	pos += 4
	if uint64(count)*4 > uint64(len(data)-pos) {
		return out
	}

	for i := uint32(0); i < count && len(data)-pos >= 4; i++ {
		cLen := bin.LittleEndian.Uint32(data[pos : pos+4])
		pos += 4
		if int64(cLen) > int64(len(data)-pos) {
			break
		}
		rawComment := string(data[pos : pos+int(cLen)])
		pos += int(cLen)

		key, val, ok := strings.Cut(rawComment, "=")
		if !ok {
			continue
		}
		keyTrim := strings.TrimSpace(key)
		if keyTrim == "" {
			continue
		}

		if strings.EqualFold(keyTrim, "METADATA_BLOCK_PICTURE") {
			if out.coverCodec == "" {
				if picBytes, ok := decodeBase64Picture(val); ok {
					if picData, codec, found := parseFLACPictureBytes(picBytes, extractCover); found {
						out.coverCodec = codec
						out.coverData = picData
					}
				}
			}
			continue
		}

		if extractCover {
			continue
		}

		if parseChapterTag(keyTrim, val, out.chapterStarts, out.chapterNames) {
			continue
		}

		if strings.TrimSpace(val) != "" {
			out.tags[strings.ToLower(keyTrim)] = val
		}
	}

	if !extractCover {
		if _, ok := out.tags["track"]; !ok {
			if tn, ok := out.tags["tracknumber"]; ok {
				out.tags["track"] = tn
			}
		}
	}

	return out
}

func decodeBase64Picture(s string) ([]byte, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil, false
	}
	if decoded, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
		return decoded, true
	}
	if decoded, err := base64.RawStdEncoding.DecodeString(trimmed); err == nil {
		return decoded, true
	}
	return nil, false
}

func parseChapterTag(key, val string, starts map[string]float64, names map[string]string) bool {
	upper := strings.ToUpper(key)
	rest, ok := strings.CutPrefix(upper, "CHAPTER")
	if !ok || rest == "" {
		return false
	}
	if id, hasName := strings.CutSuffix(rest, "NAME"); hasName {
		if isDigits(id) {
			names[id] = strings.TrimSpace(val)
			return true
		}
		return false
	}
	if isDigits(rest) {
		if sec, ok := parseChapterTimestamp(val); ok {
			starts[rest] = sec
		}
		return true
	}
	return false
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseChapterTimestamp(s string) (float64, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return 0, false
	}
	parts := strings.Split(trimmed, ":")
	switch len(parts) {
	case 3:
		h, err1 := strconv.ParseInt(parts[0], 10, 64)
		m, err2 := strconv.ParseInt(parts[1], 10, 64)
		sec, err3 := strconv.ParseFloat(parts[2], 64)
		if err1 != nil || err2 != nil || err3 != nil || h < 0 || m < 0 || m >= 60 || sec < 0 || sec >= 60 || math.IsNaN(sec) || math.IsInf(sec, 0) {
			return 0, false
		}
		return float64(h*3600+m*60) + sec, true
	case 2:
		m, err1 := strconv.ParseInt(parts[0], 10, 64)
		sec, err2 := strconv.ParseFloat(parts[1], 64)
		if err1 != nil || err2 != nil || m < 0 || sec < 0 || sec >= 60 || math.IsNaN(sec) || math.IsInf(sec, 0) {
			return 0, false
		}
		return float64(m*60) + sec, true
	case 1:
		sec, err := strconv.ParseFloat(parts[0], 64)
		if err != nil || sec < 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
			return 0, false
		}
		return sec, true
	default:
		return 0, false
	}
}

func buildChapters(starts map[string]float64, names map[string]string, duration float64) []AudioChapter {
	type indexedChapter struct {
		key   string
		start float64
		title string
	}
	items := make([]indexedChapter, 0, len(starts))
	for id, start := range starts {
		items = append(items, indexedChapter{
			key:   id,
			start: start,
			title: names[id],
		})
	}
	slices.SortStableFunc(items, func(a, b indexedChapter) int {
		if a.start < b.start {
			return -1
		}
		if a.start > b.start {
			return 1
		}
		return strings.Compare(a.key, b.key)
	})

	chapters := make([]AudioChapter, len(items))
	for i, item := range items {
		end := duration
		if i+1 < len(items) {
			end = items[i+1].start
		} else if item.start > end {
			end = item.start
		}
		chapters[i] = AudioChapter{
			ID:    int64(i),
			Start: item.start,
			End:   end,
			Title: item.title,
		}
	}
	return chapters
}

func detectImageCodec(mime string, header []byte) string {
	switch {
	case len(header) >= 2 && header[0] == 0xFF && header[1] == 0xD8:
		return "mjpeg"
	case len(header) >= 4 && header[0] == 0x89 && header[1] == 0x50 && header[2] == 0x4E && header[3] == 0x47:
		return "png"
	case len(header) >= 12 && string(header[:4]) == "RIFF" && string(header[8:12]) == "WEBP":
		return "webp"
	case len(header) >= 6 && (string(header[:6]) == "GIF87a" || string(header[:6]) == "GIF89a"):
		return "gif"
	}

	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "image/jpeg", "image/jpg":
		return "mjpeg"
	case "image/png":
		return "png"
	case "image/webp":
		return "webp"
	case "image/gif":
		return "gif"
	default:
		return ""
	}
}

func channelLayout(channels int) *string {
	var layout string
	switch channels {
	case 1:
		layout = "mono"
	case 2:
		layout = "stereo"
	case 3:
		layout = "3.0"
	case 4:
		layout = "quad"
	case 5:
		layout = "5.0"
	case 6:
		layout = "5.1"
	case 7:
		layout = "6.1"
	case 8:
		layout = "7.1"
	default:
		return nil
	}
	return &layout
}
