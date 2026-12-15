// Package uid 生成带时间前缀的 ULID 风格标识 (Crockford base32).
//
// 事件 ID / 房间 generation / matchId 共用同一套编码: 时间前缀保证字典序
// ≈ 时间序, 随机段来自 crypto/rand. 与 internal/plugin 原实现逐位一致.
package uid

import (
	"crypto/rand"
	"time"
)

// Encoding Crockford base32 (不含 I L O U)
const Encoding = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// Random 生成 16 个 Crockford 字符 (80bit 随机段)
func Random() string {
	var rnd [10]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		// crypto/rand 失败只在系统熵池异常时发生; 用时间戳填充保持可用
		// (唯一性由时间前缀与低碰撞概率兜底, 标识不是安全边界).
		now := time.Now().UnixNano()
		for i := range rnd {
			rnd[i] = byte(now >> (i * 3))
		}
	}
	b := make([]byte, 16)
	b[0] = Encoding[(rnd[0]&248)>>3]
	b[1] = Encoding[((rnd[0]&7)<<2)|((rnd[1]&192)>>6)]
	b[2] = Encoding[(rnd[1]&62)>>1]
	b[3] = Encoding[((rnd[1]&1)<<4)|((rnd[2]&240)>>4)]
	b[4] = Encoding[((rnd[2]&15)<<1)|((rnd[3]&128)>>7)]
	b[5] = Encoding[(rnd[3]&124)>>2]
	b[6] = Encoding[((rnd[3]&3)<<3)|((rnd[4]&224)>>5)]
	b[7] = Encoding[rnd[4]&31]
	b[8] = Encoding[(rnd[5]&248)>>3]
	b[9] = Encoding[((rnd[5]&7)<<2)|((rnd[6]&192)>>6)]
	b[10] = Encoding[(rnd[6]&62)>>1]
	b[11] = Encoding[((rnd[6]&1)<<4)|((rnd[7]&240)>>4)]
	b[12] = Encoding[((rnd[7]&15)<<1)|((rnd[8]&128)>>7)]
	b[13] = Encoding[(rnd[8]&124)>>2]
	b[14] = Encoding[((rnd[8]&3)<<3)|((rnd[9]&224)>>5)]
	b[15] = Encoding[rnd[9]&31]
	return string(b)
}

// New 生成 "prefix_" + 26 字符 ULID (48bit 毫秒时间 + 80bit 随机).
//
// 生成一次即固定, 重试与重放复用同一标识 (消费方据此去重).
func New(prefix string, now time.Time) string {
	var b [26]byte
	ms := now.UnixMilli()
	for i := 9; i >= 0; i-- {
		b[i] = Encoding[ms&31]
		ms >>= 5
	}
	copy(b[10:], Random())
	return prefix + "_" + string(b[:])
}
