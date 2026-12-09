package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hajimehoshi/go-mp3"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// roomRecording is one recording a replay reads, as the unit's recorder
// saved it: an MP3, the WAV it keeps when encoding fails, or the raw PCM it
// keeps when saving fails. It holds samples mono samples at rate, read as
// they play (open); its first sample was taken at startedAt, by its owner,
// the session that recorded it, and cuts are the spans segment deletions cut
// out of it, in order. shift is how much later than startedAt a timeline
// lays it, past a merge overlap (layRoomAudio).
type roomRecording struct {
	path      string
	owner     string
	rate      int
	samples   int
	startedAt time.Time
	shift     time.Duration
	cuts      []storage.RecordingCut
	open      func() (sampleStream, error)
}

// sampleStream reads a recording's mono samples in order; read returns
// io.EOF once none is left.
type sampleStream interface {
	read(dst []int16) (int, error)
	close() error
}

// readRecordingFile finds what recording path holds: by its extension, an
// MP3, a WAV, or raw PCM16 mono at rawRate.
func readRecordingFile(path string, rawRate int) (*roomRecording, error) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".wav":
		return readWAVFile(path)
	case ".mp3":
		return readMP3File(path)
	case ".pcm":
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if rawRate <= 0 {
			return nil, errors.New("a raw recording needs its sample rate")
		}
		samples := int(info.Size() / 2)
		return &roomRecording{path: path, rate: rawRate, samples: samples, open: func() (sampleStream, error) {
			f, err := os.Open(path)
			if err != nil {
				return nil, err
			}
			return &pcmStream{file: f, r: bufio.NewReaderSize(f, 1<<16), channels: 1, left: samples}, nil
		}}, nil
	}
	return nil, errors.New("it is neither MP3, WAV nor raw PCM")
}

// readWAVFile reads the header of a RIFF WAVE file of 16-bit PCM, any rate
// and channels: its data plays downmixed to mono.
func readWAVFile(path string) (*roomRecording, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var head [12]byte
	if _, err := io.ReadFull(f, head[:]); err != nil || string(head[:4]) != "RIFF" || string(head[8:]) != "WAVE" {
		return nil, errors.New("no RIFF WAVE header")
	}
	channels, rate := 0, 0
	for offset := int64(12); ; {
		var chunk [8]byte
		if _, err := f.ReadAt(chunk[:], offset); err != nil {
			return nil, errors.New("no data chunk")
		}
		id, size := string(chunk[:4]), int64(binary.LittleEndian.Uint32(chunk[4:]))
		switch id {
		case "fmt ":
			var body [16]byte
			if _, err := f.ReadAt(body[:], offset+8); err != nil {
				return nil, errors.New("a short fmt chunk")
			}
			if format, bits := binary.LittleEndian.Uint16(body[:]), binary.LittleEndian.Uint16(body[14:]); format != 1 || bits != 16 {
				return nil, fmt.Errorf("format %d of %d bits, not 16-bit PCM", format, bits)
			}
			channels, rate = int(binary.LittleEndian.Uint16(body[2:])), int(binary.LittleEndian.Uint32(body[4:]))
		case "data":
			if channels <= 0 || rate <= 0 {
				return nil, errors.New("no fmt chunk before its data")
			}
			info, err := f.Stat()
			if err != nil {
				return nil, err
			}
			dataAt := offset + 8
			samples := int(min(size, info.Size()-dataAt) / int64(2*channels))
			return &roomRecording{path: path, rate: rate, samples: samples, open: func() (sampleStream, error) {
				f, err := os.Open(path)
				if err != nil {
					return nil, err
				}
				if _, err := f.Seek(dataAt, io.SeekStart); err != nil {
					_ = f.Close()
					return nil, err
				}
				return &pcmStream{file: f, r: bufio.NewReaderSize(f, 1<<16), channels: channels, left: samples}, nil
			}}, nil
		}
		offset += 8 + size + size%2 // a chunk of odd size is padded
	}
}

// readMP3File reads an MP3's frames' headers, and its LAME tag's encoder
// delay and padding (lameTrims), which are trimmed from what it plays: the
// decoder gives the encoder's delay and its own ahead of the first sample
// recorded, and padding after the last.
func readMP3File(path string) (*roomRecording, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 64<<10)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	skip, pad := lameTrims(head[:n])
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	d, err := mp3.NewDecoder(f)
	if err != nil {
		return nil, err
	}
	decoded := int(d.Length() / 4) // go-mp3 gives 16-bit stereo
	samples, rate := max(0, decoded-skip-pad), d.SampleRate()
	return &roomRecording{path: path, rate: rate, samples: samples, open: func() (sampleStream, error) {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		d, err := mp3.NewDecoder(f)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		s := &pcmStream{file: f, r: bufio.NewReaderSize(d, 1<<16), channels: 2, left: skip + samples}
		if err := s.discard(skip); err != nil {
			_ = f.Close()
			return nil, err
		}
		return s, nil
	}}, nil
}

// mp3DecoderDelay is how many samples an MP3 decoder gives ahead of the
// encoder's own delay: its synthesis filterbank's, as the LAME tag's readers
// count it.
const mp3DecoderDelay = 529

// lameTrims is how many samples to drop from the start and the end of an
// MP3 that data begins: its Xing or Info frame, which decodes to silence,
// the encoder's delay and the decoder's (mp3DecoderDelay), and the
// encoder's padding less the decoder's delay, as its LAME tag names them
// (LAME and ffmpeg write one). Without the tag it drops nothing.
func lameTrims(data []byte) (skip, pad int) {
	pos := 0
	if len(data) >= 10 && string(data[:3]) == "ID3" {
		size := int(data[6]&0x7f)<<21 | int(data[7]&0x7f)<<14 | int(data[8]&0x7f)<<7 | int(data[9]&0x7f)
		pos = 10 + size
		if data[5]&0x10 != 0 {
			pos += 10 // a footer
		}
	}
	if pos+4 > len(data) || data[pos] != 0xff || data[pos+1]&0xe0 != 0xe0 {
		return 0, 0
	}
	version, mono := (data[pos+1]>>3)&3, (data[pos+3]>>6)&3 == 3
	sideInfo, perFrame := 17, 576 // MPEG-2 and 2.5
	if version == 3 {             // MPEG-1
		sideInfo, perFrame = 32, 1152
		if mono {
			sideInfo = 17
		}
	} else if mono {
		sideInfo = 9
	}
	tag := pos + 4 + sideInfo
	if tag+8 > len(data) || (string(data[tag:tag+4]) != "Xing" && string(data[tag:tag+4]) != "Info") {
		return 0, 0
	}
	flags := binary.BigEndian.Uint32(data[tag+4:])
	lame := tag + 8
	for _, field := range []struct {
		bit  uint32
		size int
	}{{1, 4}, {2, 4}, {4, 100}, {8, 4}} {
		if flags&field.bit != 0 {
			lame += field.size
		}
	}
	if lame+24 > len(data) {
		return perFrame, 0
	}
	delay := int(data[lame+21])<<4 | int(data[lame+22])>>4
	padding := int(data[lame+22]&0x0f)<<8 | int(data[lame+23])
	return perFrame + delay + mp3DecoderDelay, max(0, padding-mp3DecoderDelay)
}

// pcmStream reads PCM16 LE of channels interleaved channels from r, at most
// left samples, downmixed to mono.
type pcmStream struct {
	file     *os.File
	r        io.Reader
	channels int
	left     int
	buf      []byte
}

func (s *pcmStream) read(dst []int16) (int, error) {
	if s.left <= 0 {
		return 0, io.EOF
	}
	n := min(len(dst), s.left)
	frame := 2 * s.channels
	if cap(s.buf) < n*frame {
		s.buf = make([]byte, n*frame)
	}
	got, err := io.ReadFull(s.r, s.buf[:n*frame])
	n = got / frame
	for i := range n {
		sum := 0
		for c := range s.channels {
			sum += int(int16(binary.LittleEndian.Uint16(s.buf[i*frame+2*c:])))
		}
		dst[i] = int16(sum / s.channels)
	}
	s.left -= n
	switch {
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		s.left = 0
		if n == 0 {
			return 0, io.EOF
		}
	case err != nil:
		return n, err
	}
	return n, nil
}

// discard reads n samples and drops them.
func (s *pcmStream) discard(n int) error {
	buf := make([]int16, 4096)
	for n > 0 {
		got, err := s.read(buf[:min(n, len(buf))])
		n -= got
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *pcmStream) close() error { return s.file.Close() }
