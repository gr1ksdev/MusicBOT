package stream

import (
	"bufio"
	"bytes"
	"io"
	"testing"
)

func oggPage(payload []byte, segments []byte) []byte {
	var buf bytes.Buffer
	header := make([]byte, 27)
	copy(header, "OggS")
	header[26] = byte(len(segments))
	buf.Write(header)
	buf.Write(segments)
	buf.Write(payload)
	return buf.Bytes()
}

func TestOggDemuxerPackets(t *testing.T) {
	var streamBuf bytes.Buffer
	streamBuf.Write(oggPage([]byte("hello"), []byte{5}))
	streamBuf.Write(oggPage([]byte("world!"), []byte{6}))

	d := &OggDemuxer{r: bufio.NewReader(&streamBuf)}
	p1, err := d.Next()
	if err != nil {
		t.Fatal(err)
	}
	if string(p1) != "hello" {
		t.Fatalf("p1 = %q", p1)
	}
	p2, err := d.Next()
	if err != nil {
		t.Fatal(err)
	}
	if string(p2) != "world!" {
		t.Fatalf("p2 = %q", p2)
	}
	if _, err := d.Next(); err != io.EOF {
		t.Fatalf("expected EOF, got %v", err)
	}
}

func TestOggDemuxerPacketSpanningPages(t *testing.T) {
	big := bytes.Repeat([]byte("a"), 300)
	var streamBuf bytes.Buffer
	streamBuf.Write(oggPage(big[:255], []byte{255}))
	streamBuf.Write(oggPage(big[255:], []byte{45}))

	d := &OggDemuxer{r: bufio.NewReader(&streamBuf)}
	pkt, err := d.Next()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pkt, big) {
		t.Fatalf("spanning packet len=%d, want 300", len(pkt))
	}
}

func TestOggDemuxerRejectsGarbage(t *testing.T) {
	d := &OggDemuxer{r: bufio.NewReader(bytes.NewReader([]byte("not ogg at all.........")))}
	if _, err := d.Next(); err == nil {
		t.Fatal("expected error for garbage input")
	}
}
