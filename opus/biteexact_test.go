// 文件说明：内嵌 go-opus 优化的 bit-exact 回归——固定输入的解码/编码输出
// 以 SHA256 固化，任何优化不得改变输出（定点整数语义保证可严格保持）。
package opus

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"testing"
)

// TestBitExactDecode 固定码流解码输出的哈希回归。
func TestBitExactDecode(t *testing.T) {
	dec, err := NewDecoder(48000, 2)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(0xB17E))
	pcm := make([]int16, 1920)
	opusBuf := make([]byte, 800)
	var packets [][]byte
	// 用基线编码器生成 64 帧固定码流
	enc2, err := NewEncoder(EncoderConfig{SampleRate: 48000, Channels: 2, Bitrate: 64000, FrameDurationMs: 20})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 64; i++ {
		for j := range pcm {
			pcm[j] = int16(rng.Intn(65536) - 32768)
		}
		n, err := enc2.Encode(pcm, opusBuf)
		if err != nil {
			t.Fatal(err)
		}
		packets = append(packets, append([]byte(nil), opusBuf[:n]...))
	}
	out := make([]int16, 1920)
	h := sha256.New()
	for _, p := range packets {
		n, err := dec.Decode(p, out)
		if err != nil {
			t.Fatal(err)
		}
		h.Write([]byte(fmt.Sprintf("%d:", n)))
		for _, v := range out[:n*2] {
			h.Write([]byte{byte(v), byte(v >> 8)})
		}
	}
	sum := hex.EncodeToString(h.Sum(nil))
	t.Logf("解码输出 SHA256=%s", sum)
	// 基线哈希：内嵌副本未优化时固化；优化后必须逐位一致
	const want = "212baa308703a3ba049724fe84e743094ea3bf3d3d73b5d30e02b635df3c4836"
	if want != "REPLACE_AFTER_BASELINE" && sum != want {
		t.Fatalf("解码输出变化！got=%s want=%s", sum, want)
	}
}
