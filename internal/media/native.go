package media

import (
	"math"
	"os"
	"path/filepath"
	"strings"
)

// forceExternalMedia disables the pure-Go native prober, cover extractor, and
// image resizer when MONSTRO_FORCE_FFMPEG=1 or MONSTRO_FORCE_FFPROBE=1 is set
// (used for A/B benchmarking or debugging).
func forceExternalMedia() bool {
	return os.Getenv("MONSTRO_FORCE_FFMPEG") == "1" || os.Getenv("MONSTRO_FORCE_FFPROBE") == "1"
}

func probeNative(path string) (*AudioProbe, bool) {
	ext := strings.ToLower(filepath.Ext(path))
	var fn func(*os.File, int64) (*AudioProbe, bool)
	switch ext {
	case ".m4b", ".m4a", ".mp4", ".m4p", ".mov", ".3gp":
		fn = probeMP4
	case ".mp3":
		fn = probeMP3
	case ".flac":
		fn = probeFLAC
	case ".opus", ".ogg", ".oga":
		fn = probeOgg
	default:
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() || info.Size() <= 0 {
		return nil, false
	}
	probed, ok := fn(f, info.Size())
	if ok && probed != nil {
		// ffprobe -of json formats duration with %.6f (microsecond precision).
		probed.Duration = math.Round(probed.Duration*1e6) / 1e6
	}
	return probed, ok
}

func extractCoverNative(audioPath, coverPath string) bool {
	ext := strings.ToLower(filepath.Ext(audioPath))
	var fn func(*os.File, int64) ([]byte, string, bool)
	switch ext {
	case ".m4b", ".m4a", ".mp4", ".m4p", ".mov", ".3gp":
		fn = extractCoverMP4
	case ".mp3":
		fn = extractCoverMP3
	case ".flac":
		fn = extractCoverFLAC
	case ".opus", ".ogg", ".oga":
		fn = extractCoverOgg
	default:
		return false
	}
	f, err := os.Open(audioPath)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() || info.Size() <= 0 {
		return false
	}
	data, codec, ok := fn(f, info.Size())
	if !ok || len(data) == 0 || !coverCodecMatchesExt(codec, filepath.Ext(coverPath)) {
		return false
	}
	return writeFileAtomic(coverPath, data)
}

func coverCodecMatchesExt(codec, ext string) bool {
	switch strings.ToLower(ext) {
	case ".jpg", ".jpeg":
		return codec == "mjpeg"
	case ".png":
		return codec == "png"
	case ".webp":
		return codec == "webp"
	case ".gif":
		return codec == "gif"
	default:
		return false
	}
}

func writeFileAtomic(path string, data []byte) bool {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".cover-*")
	if err != nil {
		return false
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return false
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return false
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return false
	}
	return true
}
