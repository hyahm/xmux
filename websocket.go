package xmux

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// websocket 实现的公开错误。
var (
	// ErrConnectClosed 表示连接已经关闭。
	ErrConnectClosed = errors.New("connect closed")
	// ErrorType 表示帧类型不支持。
	ErrorType = errors.New("type error")
	// ErrorProtocol 表示帧不符合 websocket 协议。
	ErrorProtocol = errors.New("protocol undefined")
	// ErrorGetLenth 表示读取扩展长度失败。
	//
	// Deprecated: 仅为兼容保留，读取失败现在返回底层连接的原始错误。
	ErrorGetLenth = errors.New("get length error")
	// ErrorGetMsg 表示读取数据失败。
	//
	// Deprecated: 仅为兼容保留，读取失败现在返回底层连接的原始错误（如 io.EOF、超时等）。
	ErrorGetMsg = errors.New("read data error")
	// ErrorMsgNotEnough 表示数据长度不足。
	//
	// Deprecated: 仅为兼容保留，io.ReadFull 已经保证了数据完整性。
	ErrorMsgNotEnough = errors.New("data length not enough")
	// ErrorNotFoundHandle 表示缺少 handler。
	ErrorNotFoundHandle = errors.New("please write a Handle")
	// ErrorRespose 表示 ResponseWriter 不支持 Hijacker。
	ErrorRespose = errors.New("websocket: response does not implement http.Hijacker")
	// ErrorHandshake 表示客户端在握手完成前就发送了数据。
	ErrorHandshake = errors.New("websocket: client sent data before handshake is complete")
	// ErrorNoWebsocketKey 表示请求缺少 Sec-WebSocket-Key 头。
	ErrorNoWebsocketKey = errors.New("not found Sec-WebSocket-Key")
	// ErrMessageTooLarge 表示消息超过 SetMaxMessageSize 设置的上限。
	ErrMessageTooLarge = errors.New("message too large")
)

// WsHandler 是 websocket 路由处理器的约定接口。
type WsHandler interface {
	Websocket(w http.ResponseWriter, r *http.Request)
}

// 包结构如下

// Frame format:
// ​​
//       0                   1                   2                   3
//       0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1
//      +-+-+-+-+-------+-+-------------+-------------------------------+
//      |F|R|R|R| opcode|M| Payload len |    Extended payload length    |
//      |I|S|S|S|  (4)  |A|     (7)     |             (16/64)           |
//      |N|V|V|V|       |S|             |   (if payload len==126/127)   |
//      | |1|2|3|       |K|             |                               |
//      +-+-+-+-+-------+-+-------------+ - - - - - - - - - - - - - - - +
//      |     Extended payload length continued, if payload len == 127  |
//      + - - - - - - - - - - - - - - - +-------------------------------+
//      |                               |Masking-key, if MASK set to 1  |
//      +-------------------------------+-------------------------------+
//      | Masking-key (continued)       |          Payload Data         |
//      +-------------------------------- - - - - - - - - - - - - - - - +
//      :                     Payload Data continued ...                :
//      + - - - - - - - - - - - - - - - - - - - - - - - - - - - - - - - +
//      |                     Payload Data continued ...                |
//      +---------------------------------------------------------------+

// opcode ：操作码
//
// 0x0表示附加数据帧（continuation，分片消息的后续帧）
// 0x1表示文本数据帧
// 0x2表示二进制数据帧
// 0x3 - 7暂时无定义，为以后的非控制帧保留
// 0x8表示连接关闭
// 0x9表示ping
// 0xA表示pong
// 0xB - F暂时无定义，为以后的控制帧保留

// 这里可以看出，其实本身的websocket中已经定义了ping和pong的操作。
// 遗憾的是，浏览器客户端并没有提供直接操作包的能力，也没有提供类似于ws.ping() ws.pong()的api，
// 导致我们如果需要从客户端发起ping操作，只能在传输数据中定义。
// 但是如果是从服务端发起的ping，
// 浏览器客户端会自动响应pong操作，且这个交互对于客户端来说是无感知的。
// 所以在使用websocket服务的时候还是尽量使用服务端发起ping操作，
// 这样可以减少传输内容（不需要传数据来表明），且减少客户端的操作。

// Mask： 是否含有掩码
// 一般客户端发送给服务端的数据都需要使用32位掩码进行处理，服务端则不需要。
// Payload len 发送数据的长度。
// 掩码处理逻辑如下（按位异或，key 4 字节循环使用）：
//
//	const data = payloadData.map((item, index) => {
//	 const j = index % 4;
//	 return item ^ maskKey[j];
//	})

// 帧类型常量：完整首字节（FIN 位 + 4 位 opcode），可直接传给 SendMessage。
const (
	TypeMsg    = byte(129) // FIN + 文本帧
	TypeBinary = byte(130) // FIN + 二进制帧
	TypeClose  = byte(136) // FIN + 关闭帧
	TypePing   = byte(137) // FIN + ping 帧
	TypePong   = byte(138) // FIN + pong 帧
)

// 4 位 opcode 内部常量。
const (
	opContinuation byte = 0x0
	opText         byte = 0x1
	opBinary       byte = 0x2
	opClose        byte = 0x8
	opPing         byte = 0x9
	opPong         byte = 0xA
)

const (
	// websocketGUID 是 RFC 6455 握手时约定的固定 magic 字符串。
	websocketGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	// maxControlPayload 控制帧（ping/pong/close）payload 最大长度，RFC 6455 5.5。
	maxControlPayload = 125
)

// BaseWs 是建立在原生 net.Conn 之上的轻量 websocket 连接。
//
// 写方法（SendMessage/Ping/Pong/Close 等）并发安全，可以在多个 goroutine
// 中同时调用，内部通过互斥锁保证帧不会交错；读取方法（ReadBytes/ReadMessage）
// 应当在同一个 goroutine 中串行调用（一个连接一个读循环是 websocket 的标准用法）。
// 连接是否存活以 ReadBytes 返回的错误为准，不建议直接判读 Conn 字段。
type BaseWs struct {
	Conn       net.Conn
	RemoteAddr string
	// IsExtras 表示当前正在接收分片消息（历史上用于标记附加数据帧）。
	IsExtras bool

	// mu 保护 Conn 的替换/关闭与写路径，保证并发写时帧不交错。
	mu sync.Mutex
	// readFrom 是读取数据源，优先复用 hijack 得到的 bufio 缓冲以减少系统调用。
	readFrom io.Reader
	// maxMessageSize 单条消息（含分片重组后的总长）大小上限，0 表示不限制。
	maxMessageSize atomic.Int64
	// 以下字段只在读 goroutine 中访问，用于分片消息重组。
	frag       []byte // 分片累积缓冲
	fragOpcode byte   // 分片消息首帧的完整首字节
	inFrag     bool   // 是否处于分片消息中
}

// Ping 发送一个 ping 控制帧，浏览器等标准客户端会自动回复 pong。
// ReadBytes 收到对端的 pong 后会以 (TypePong, payload, nil) 返回。
func (xws *BaseWs) Ping(ping []byte) error {
	return xws.SendMessage(ping, TypePing)
}

// Pong 发送一个 pong 控制帧，一般用于手动响应自定义的 ping 协议。
func (xws *BaseWs) Pong(pong []byte) error {
	return xws.SendMessage(pong, TypePong)
}

// SetMaxMessageSize 设置单条消息的最大长度（含分片重组后的总长），
// 超过上限时 ReadBytes 返回 ErrMessageTooLarge 并断开连接。
// n 小于等于 0 表示不限制（默认值）。
func (xws *BaseWs) SetMaxMessageSize(n int64) {
	xws.maxMessageSize.Store(n)
}

// SetReadDeadline 设置底层连接的读超时，超时后 ReadBytes 返回超时类型的 net.Error。
func (xws *BaseWs) SetReadDeadline(t time.Time) error {
	return xws.setDeadline(func(c net.Conn) error { return c.SetReadDeadline(t) })
}

// SetWriteDeadline 设置底层连接的写超时，超时后 SendMessage 返回错误并关闭连接。
func (xws *BaseWs) SetWriteDeadline(t time.Time) error {
	return xws.setDeadline(func(c net.Conn) error { return c.SetWriteDeadline(t) })
}

// SetDeadline 同时设置底层连接的读、写超时。
func (xws *BaseWs) SetDeadline(t time.Time) error {
	return xws.setDeadline(func(c net.Conn) error { return c.SetDeadline(t) })
}

// setDeadline 在锁内对当前连接设置超时。
func (xws *BaseWs) setDeadline(f func(net.Conn) error) error {
	xws.mu.Lock()
	defer xws.mu.Unlock()
	if xws.Conn == nil {
		return ErrConnectClosed
	}
	return f(xws.Conn)
}

// ReadMessage 读取一条完整消息，数据以 string 返回。
// 具体行为（分片重组、ping/pong/close 处理）参见 ReadBytes。
func (xws *BaseWs) ReadMessage() (byte, string, error) {
	t, d, err := xws.ReadBytes()
	return t, string(d), err
}

// ReadBytes 读取一条完整消息，返回帧类型（TypeMsg/TypeBinary 等完整首字节）与数据。
//
// 内部自动处理：
//   - ping 帧：自动回复 pong（回显 payload）后返回 (TypePing, payload, nil)；
//   - pong 帧：返回 (TypePong, payload, nil)；
//   - close 帧：回复 close 并断开连接，返回 (TypeClose, payload, ErrConnectClosed)；
//   - 分片消息（FIN=0 的首帧 + 若干 continuation 帧）：持续读取直至 FIN=1，
//     返回重组后的完整消息，不会把分片当独立消息返回。
//
// 读取失败时返回底层连接的原始错误（如 io.EOF、超时等），便于调用方区分
// 断连、超时与其他 IO 异常。
func (xws *BaseWs) ReadBytes() (byte, []byte, error) {
	for {
		hdr0, fin, payload, err := xws.readFrame()
		if err != nil {
			if err == ErrMessageTooLarge { // 超限属于恶意行为，直接断开连接
				xws.closeConn()
			}
			return 0, nil, err
		}
		switch hdr0 & 0x0f {
		case opClose:
			return xws.handleClose(payload)
		case opPing:
			return xws.handlePing(payload)
		case opPong:
			return TypePong, payload, nil
		case opText, opBinary, opContinuation:
			if typ, msg, done, err := xws.handleDataFrame(hdr0, fin, payload); done || err != nil {
				return typ, msg, err
			}
		default:
			return hdr0, nil, ErrorProtocol
		}
	}
}

// handleClose 回复 close 帧并断开本地连接。
func (xws *BaseWs) handleClose(payload []byte) (byte, []byte, error) {
	xws.SendMessage([]byte{}, TypeClose)
	xws.closeConn()
	return TypeClose, payload, ErrConnectClosed
}

// handlePing 自动回复 pong，并按协议要求回显 ping 的 payload。
func (xws *BaseWs) handlePing(payload []byte) (byte, []byte, error) {
	if err := xws.SendMessage(payload, TypePong); err != nil {
		return TypePing, nil, err
	}
	return TypePing, payload, nil
}

// handleDataFrame 处理数据帧的分片重组。
// 消息未重组完成时返回 done=false，ReadBytes 会继续读取后续帧。
func (xws *BaseWs) handleDataFrame(hdr0 byte, fin bool, payload []byte) (byte, []byte, bool, error) {
	if hdr0&0x0f != opContinuation { // text/binary 首帧
		if xws.inFrag { // 分片消息被新数据帧打断，违反 RFC 6455 5.4.1
			return hdr0, nil, true, ErrorProtocol
		}
		if fin { // 单帧完整消息
			return hdr0, payload, true, nil
		}
		xws.inFrag = true
		xws.fragOpcode = hdr0
		xws.frag = append(xws.frag[:0], payload...)
		xws.IsExtras = true
		return 0, nil, false, nil
	}
	if !xws.inFrag { // 不在分片消息中却收到 continuation 帧
		return hdr0, nil, true, ErrorProtocol
	}
	xws.frag = append(xws.frag, payload...)
	if max := xws.maxMessageSize.Load(); max > 0 && int64(len(xws.frag)) > max {
		xws.closeConn()
		return 0, nil, true, ErrMessageTooLarge
	}
	if !fin {
		xws.IsExtras = true
		return 0, nil, false, nil
	}
	msg := xws.frag
	xws.frag, xws.inFrag, xws.IsExtras = nil, false, false
	return xws.fragOpcode | 0x80, msg, true, nil
}

// readFrame 从连接读取一个完整的 websocket 帧（不做分片重组）。
// 返回值为原始首字节（含 FIN 位）、FIN 标记与解掩码后的 payload。
func (xws *BaseWs) readFrame() (hdr0 byte, fin bool, payload []byte, err error) {
	c, src := xws.readSource()
	if c == nil {
		return 0, false, nil, ErrConnectClosed
	}
	var hdr [2]byte
	if _, err = io.ReadFull(src, hdr[:]); err != nil {
		return 0, false, nil, err
	}
	hdr0, fin = hdr[0], hdr[0]&0x80 != 0
	if hdr[0]&0x70 != 0 { // 未协商扩展时 RSV1-3 必须为 0
		return hdr0, fin, nil, ErrorProtocol
	}
	masked := hdr[1]&0x80 != 0
	length, err := readFrameLength(src, int64(hdr[1]&0x7f))
	if err != nil {
		return hdr0, fin, nil, err
	}
	if hdr0&0x08 != 0 && length > maxControlPayload { // 控制帧 payload 不允许超过 125
		return hdr0, fin, nil, ErrorProtocol
	}
	var mask [4]byte
	if masked { // 只有 MASK 位为 1 时才存在掩码，无条件读取会导致解析错位
		if _, err = io.ReadFull(src, mask[:]); err != nil {
			return hdr0, fin, nil, err
		}
	}
	if max := xws.maxMessageSize.Load(); max > 0 && length > max {
		return hdr0, fin, nil, ErrMessageTooLarge
	}
	payload = make([]byte, length)
	if _, err = io.ReadFull(src, payload); err != nil {
		return hdr0, fin, nil, err
	}
	if masked {
		applyMask(payload, mask)
	}
	return hdr0, fin, payload, nil
}

// readFrameLength 读取 126/127 标记对应的 16/64 位扩展长度。
func readFrameLength(src io.Reader, length int64) (int64, error) {
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(src, ext[:]); err != nil {
			return 0, err
		}
		return int64(binary.BigEndian.Uint16(ext[:])), nil
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(src, ext[:]); err != nil {
			return 0, err
		}
		l := int64(binary.BigEndian.Uint64(ext[:]))
		if l < 0 { // 最高位必须为 0
			return 0, ErrorGetLenth
		}
		return l, nil
	}
	return length, nil
}

// applyMask 使用 4 字节掩码对数据做按位异或解码（RFC 6455 5.3）。
func applyMask(data []byte, key [4]byte) {
	for i := range data {
		data[i] ^= key[i&3]
	}
}

// readSource 返回当前连接快照与读取源。
// 读取源优先使用 hijack 得到的 bufio 缓冲，减少小帧读取的系统调用。
func (xws *BaseWs) readSource() (net.Conn, io.Reader) {
	xws.mu.Lock()
	c := xws.Conn
	xws.mu.Unlock()
	if c == nil {
		return nil, nil
	}
	if xws.readFrom != nil {
		return c, xws.readFrom
	}
	return c, c
}

// SendMessage 按指定帧类型发送一条消息，typ 使用 TypeMsg/TypeBinary 等常量。
// 该方法并发安全，可以在多个 goroutine 中同时调用，帧内容不会交错。
// 发送失败会关闭底层连接并返回错误。
func (xws *BaseWs) SendMessage(msg []byte, typ byte) error {
	xws.mu.Lock()
	defer xws.mu.Unlock()
	return xws.writeFrameLocked(msg, typ)
}

// writeFrameLocked 在已持有写锁的前提下构造并发送一个帧。
// 帧头使用栈上缓冲构造，避免旧实现中 bytes.Buffer + binary.Write 的反射开销。
func (xws *BaseWs) writeFrameLocked(msg []byte, typ byte) error {
	if xws.Conn == nil {
		return ErrConnectClosed
	}
	l := len(msg)
	var hdr [10]byte
	hdr[0] = typ
	n := 2 // 帧头长度
	switch {
	case l < 126:
		hdr[1] = byte(l)
	case l < 1<<16:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(l))
		n = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(l))
		n = 10
	}
	send := make([]byte, n, n+l)
	copy(send, hdr[:n])
	send = append(send, msg...)
	if _, err := xws.Conn.Write(send); err != nil {
		xws.Conn.Close()
		xws.Conn = nil
		return err
	}
	return nil
}

// Close 优雅关闭连接：尽力发送一个 close 帧通知对端，随后关闭底层连接。
// 连接关闭后 Conn 置为 nil，重复调用返回 ErrConnectClosed。
func (xws *BaseWs) Close() error {
	xws.mu.Lock()
	defer xws.mu.Unlock()
	if xws.Conn == nil {
		return ErrConnectClosed
	}
	xws.writeFrameLocked([]byte{}, TypeClose) // 尽力通知对端，失败可以忽略
	err := xws.Conn.Close()
	xws.Conn = nil
	return err
}

// closeConn 直接关闭底层连接并清空 Conn（不发送 close 帧）。
func (xws *BaseWs) closeConn() {
	xws.mu.Lock()
	defer xws.mu.Unlock()
	if xws.Conn != nil {
		xws.Conn.Close()
		xws.Conn = nil
	}
}

// UpgradeWebSocket 将一个 HTTP 请求升级为 websocket 连接（RFC 6455 握手）。
//
// 握手成功后返回 *BaseWs；此时 ResponseWriter 底层连接已被劫持（hijack），
// 后续读写均通过 BaseWs 进行。握手失败时会返回相应错误，并保证不泄漏连接。
func UpgradeWebSocket(w http.ResponseWriter, r *http.Request) (*BaseWs, error) {
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		w.WriteHeader(http.StatusBadGateway)
		return nil, ErrorNoWebsocketKey
	}
	h, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, ErrorRespose.Error(), http.StatusInternalServerError)
		return nil, ErrorRespose
	}
	netConn, brw, err := h.Hijack()
	if err != nil {
		return nil, err
	}
	if brw.Reader.Buffered() > 0 { // 客户端在握手完成前发送了数据，关闭连接避免泄漏
		netConn.Close()
		return nil, ErrorHandshake
	}
	header := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Accept: " + computeAcceptKey(key) + "\r\n" +
		"Upgrade: websocket\r\n\r\n"
	if _, err := netConn.Write([]byte(header)); err != nil {
		netConn.Close()
		return nil, err
	}
	return &BaseWs{
		Conn:       netConn,
		RemoteAddr: r.RemoteAddr,
		readFrom:   brw.Reader, // 复用 hijack 的缓冲读，减少系统调用
	}, nil
}

// computeAcceptKey 计算 RFC 6455 握手所需的 Sec-WebSocket-Accept。
func computeAcceptKey(key string) string {
	h := sha1.New()
	h.Write([]byte(key + websocketGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}
