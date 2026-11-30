package tgaccount

import (
	"bytes"
	"testing"

	"github.com/cockroachdb/errors"
	"github.com/gotd/td/tg"

	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
)

// TestExtractTGMediaVideoThumb 验证 MTProto 视频文档同时提取主视频 SourceRef 与最佳清晰封面 ThumbSourceRef。
func TestExtractTGMediaVideoThumb(t *testing.T) {
	t.Parallel()
	doc := &tg.Document{
		ID:            987654321,
		AccessHash:    11223344,
		FileReference: []byte{1, 2, 3},
		MimeType:      "video/mp4",
		Size:          64 << 20,
		Thumbs: []tg.PhotoSizeClass{
			&tg.PhotoStrippedSize{Type: "i", Bytes: []byte{0x01, 0x02}},
			&tg.PhotoSize{Type: "s", W: 90, H: 60, Size: 1200},
			&tg.PhotoSize{Type: "m", W: 320, H: 180, Size: 8400},
		},
		Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeVideo{W: 1920, H: 1080, Duration: 42.5},
			&tg.DocumentAttributeFilename{FileName: "demo.mp4"},
		},
	}
	media := extractTGMedia(&tg.MessageMediaDocument{Document: doc, Video: true})
	if len(media) != 1 {
		t.Fatalf("expected 1 media, got %d", len(media))
	}
	m := media[0]
	if m.Kind != conversation.AttachmentVideo || m.AutoFetch || m.Filename != "demo.mp4" || m.ThumbSourceRef == "" {
		t.Fatalf("unexpected extracted media: %+v", m)
	}
	thumbRef, err := decodeMediaRef(m.ThumbSourceRef)
	if err != nil {
		t.Fatalf("decode thumb ref: %v", err)
	}
	if thumbRef.Kind != "doc" || thumbRef.ID != doc.ID || thumbRef.ThumbSize != "m" || thumbRef.Size != 8400 {
		t.Fatalf("unexpected thumb ref: %+v", thumbRef)
	}
}

// TestOrderedPipeWriterReassembly 验证并行分块乱序写入时按偏移量重组、超限拦截与空洞检测。
func TestOrderedPipeWriterReassembly(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	ow := &orderedPipeWriter{w: &out, maxBytes: 12}

	// 先到第 3 块、第 2 块，最后到第 1 块，应按序完整刷出。
	if _, err := ow.WriteAt([]byte("IJKL"), 8); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("should buffer out-of-order chunk, got %q", out.String())
	}
	if _, err := ow.WriteAt([]byte("EFGH"), 4); err != nil {
		t.Fatal(err)
	}
	if _, err := ow.WriteAt([]byte("ABCD"), 0); err != nil {
		t.Fatal(err)
	}
	if err := ow.CheckComplete(); err != nil {
		t.Fatalf("check complete: %v", err)
	}
	if out.String() != "ABCDEFGHIJKL" {
		t.Fatalf("reassembled = %q, want ABCDEFGHIJKL", out.String())
	}

	// 超出 maxBytes 立即返回 ErrMediaTooLarge。
	if _, err := ow.WriteAt([]byte("X"), 12); !errors.Is(err, channel.ErrMediaTooLarge) {
		t.Fatalf("over maxBytes err=%v, want ErrMediaTooLarge", err)
	}

	// 缺失中间块时 CheckComplete 报错。
	var gapOut bytes.Buffer
	gap := &orderedPipeWriter{w: &gapOut}
	_, _ = gap.WriteAt([]byte("ABCD"), 0)
	_, _ = gap.WriteAt([]byte("IJKL"), 8)
	if err := gap.CheckComplete(); err == nil {
		t.Fatal("expected CheckComplete to fail on missing gap")
	}
}
