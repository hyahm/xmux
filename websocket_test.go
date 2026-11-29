package xmux

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// writeClientFrame 写一个带掩码的客户端帧（RFC 6455 规定客户端到服务端必须掩码）。
func writeClientFrame(w io.Writer, first byte, payload []byte) error {
	var hdr [14]byte
	hdr[0] = first
	l := len(payload)
	n := 2
	switch {
	case l < 126:
		hdr[1] = byte(l) | 0x80
	case l < 1<<16:
		hdr[1] = 126 | 0x80
		binary.BigEndian.PutUint16(hdr[2:4], uint16(l))
		n = 4
	default:
		hdr[1] = 127 | 0x80
		binary.BigEndian.PutUint64(hdr[2:10], uint64(l))
		n = 10
	}
	var key [4]byte = [4]byte{0x37, 0xfa, 0x21, 0x3d}
	copy(hdr[n:], key[:])
	n += 4
	frame := make([]byte, n, n+l)
	copy(frame, hdr[:n])
	for i, b := range payload {
		frame = append(frame, b^key[i&3])
	}
	_, err := w.Write(frame)
	return err
}

// writeClientFrameUnmasked 写一个不带掩码的客户端帧。
func writeClientFrameUnmasked(w io.Writer, first byte, payload []byte) error {
	var hdr [10]byte
	hdr[0] = first
	l := len(payload)
	n := 2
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
	frame := append(hdr[:n:n], payload...)
	_, err := w.Write(frame)
	return err
}

// readServerFrame 从连接读取服务端发出的一个帧（服务端帧不带掩码）。
func readServerFrame(r io.Reader) (byte, []byte, error) {
	var hdr [10]byte
	if _, err := io.ReadFull(r, hdr[:2]); err != nil {
		return 0, nil, err
	}
	first := hdr[0]
	l := int64(hdr[1] & 0x7f)
	switch l {
	case 126:
		if _, err := io.ReadFull(r, hdr[2:4]); err != nil {
			return 0, nil, err
		}
		l = int64(binary.BigEndian.Uint16(hdr[2:4]))
	case 127:
		if _, err := io.ReadFull(r, hdr[2:10]); err != nil {
			return 0, nil, err
		}
		l = int64(binary.BigEndian.Uint64(hdr[2:10]))
	}
	payload := make([]byte, l)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return first, payload, nil
}

// newTCPWsPair 用本地回环 TCP 连接构造一对 BaseWs 与模拟客户端。
func newTCPWsPair(t *testing.T) (*BaseWs, net.Conn) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	type acceptResult struct {
		conn net.Conn
		err  error
	}
	ch := make(chan acceptResult, 1)
	go func() {
		c, err := l.Accept()
		ch <- acceptResult{c, err}
	}()
	client, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	r := <-ch
	if r.err != nil {
		client.Close()
		t.Fatal(r.err)
	}
	return &BaseWs{Conn: r.conn}, client
}

// TestUpgradeWebSocket_Handshake 验证端到端握手与消息回显。
func TestUpgradeWebSocket_Handshake(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := UpgradeWebSocket(w, r)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		// echo 服务
		go func() {
			for {
				typ, msg, err := ws.ReadMessage()
				if err != nil {
					return
				}
				if err := ws.SendMessage([]byte(msg), typ); err != nil {
					return
				}
			}
		}()
	}))
	defer srv.Close()

	addr := srv.Listener.Addr().String()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	rawKey := make([]byte, 16)
	if _, err := rand.Read(rawKey); err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString(rawKey)
	fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", addr, key)

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	h := sha1Sum(key)
	if got := resp.Header.Get("Sec-WebSocket-Accept"); got != h {
		t.Fatalf("accept key = %q, want %q", got, h)
	}

	// 发送一条消息验证回显
	if err := writeClientFrame(conn, TypeMsg, []byte("hello xmux")); err != nil {
		t.Fatal(err)
	}
	first, payload, err := readServerFrame(br)
	if err != nil {
		t.Fatal(err)
	}
	if first != TypeMsg || string(payload) != "hello xmux" {
		t.Fatalf("echo = (%d, %q)", first, payload)
	}
}

// sha1Sum 按握手规则计算期望的 Sec-WebSocket-Accept（输入为原始 base64 key）。
func sha1Sum(key string) string {
	return computeAcceptKey(key)
}

// TestReadBytes_Sizes 验证各种长度档位（7 位 / 16 位 / 64 位扩展长度）的读取。
func TestReadBytes_Sizes(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	sizes := []int{0, 1, 5, 125, 126, 127, 65535, 65536, 65537}
	for _, size := range sizes {
		msg := bytes.Repeat([]byte("y"), size)
		if err := writeClientFrame(client, TypeMsg, msg); err != nil {
			t.Fatal(err)
		}
		typ, got, err := ws.ReadBytes()
		if err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		if typ != TypeMsg {
			t.Fatalf("size %d: type = %d, want %d", size, typ, TypeMsg)
		}
		if !bytes.Equal(got, msg) {
			t.Fatalf("size %d: got %d bytes", size, len(got))
		}
	}
}

// TestReadBytes_UnmaskedFrame 验证 MASK 位为 0 的帧不会错位读取。
func TestReadBytes_UnmaskedFrame(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	msg := []byte("no mask frame")
	if err := writeClientFrameUnmasked(client, TypeMsg, msg); err != nil {
		t.Fatal(err)
	}
	typ, got, err := ws.ReadBytes()
	if err != nil {
		t.Fatal(err)
	}
	if typ != TypeMsg || !bytes.Equal(got, msg) {
		t.Fatalf("got (%d, %q)", typ, got)
	}
}

// TestReadBytes_Fragmented 验证分片消息会被重组为一条完整消息。
func TestReadBytes_Fragmented(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	// 首帧 text 无 FIN，两个 continuation，最后一个带 FIN
	if err := writeClientFrame(client, 0x01, []byte("Hel")); err != nil {
		t.Fatal(err)
	}
	if err := writeClientFrame(client, 0x00, []byte("lo ")); err != nil {
		t.Fatal(err)
	}
	if err := writeClientFrame(client, 0x80, []byte("World")); err != nil {
		t.Fatal(err)
	}
	typ, got, err := ws.ReadBytes()
	if err != nil {
		t.Fatal(err)
	}
	if typ != TypeMsg {
		t.Fatalf("type = %d, want TypeMsg(129)", typ)
	}
	if string(got) != "Hello World" {
		t.Fatalf("msg = %q, want %q", got, "Hello World")
	}
	if ws.IsExtras {
		t.Fatal("IsExtras should be false after complete message")
	}
}

// TestReadBytes_FragmentedBinary 验证二进制分片消息重组。
func TestReadBytes_FragmentedBinary(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	if err := writeClientFrame(client, 0x02, []byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	if err := writeClientFrame(client, 0x80, []byte{3, 4, 5}); err != nil {
		t.Fatal(err)
	}
	typ, got, err := ws.ReadBytes()
	if err != nil {
		t.Fatal(err)
	}
	if typ != TypeBinary {
		t.Fatalf("type = %d, want TypeBinary(130)", typ)
	}
	if !bytes.Equal(got, []byte{1, 2, 3, 4, 5}) {
		t.Fatalf("msg = %v", got)
	}
}

// TestReadBytes_FragmentedWithPing 验证分片消息中间插入 ping 能被正确处理。
func TestReadBytes_FragmentedWithPing(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	if err := writeClientFrame(client, 0x01, []byte("part1")); err != nil {
		t.Fatal(err)
	}
	if err := writeClientFrame(client, 0x89, []byte("hb")); err != nil { // ping
		t.Fatal(err)
	}
	// 第一次读取应返回 ping，且自动回复回显 payload 的 pong
	typ, msg, err := ws.ReadBytes()
	if err != nil {
		t.Fatal(err)
	}
	if typ != TypePing || string(msg) != "hb" {
		t.Fatalf("got (%d, %q), want ping with payload %q", typ, msg, "hb")
	}
	first, pong, err := readServerFrame(client)
	if err != nil {
		t.Fatal(err)
	}
	if first != TypePong || string(pong) != "hb" {
		t.Fatalf("pong = (%d, %q), want echo payload", first, pong)
	}

	// 继续分片并完成
	if err := writeClientFrame(client, 0x80, []byte("part2")); err != nil {
		t.Fatal(err)
	}
	typ, msg, err = ws.ReadBytes()
	if err != nil {
		t.Fatal(err)
	}
	if typ != TypeMsg || string(msg) != "part1part2" {
		t.Fatalf("got (%d, %q)", typ, msg)
	}
}

// TestReadBytes_Pong 验证收到 pong 帧不再返回协议错误（旧版 bug）。
func TestReadBytes_Pong(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	if err := writeClientFrame(client, 0x8A, []byte("hb")); err != nil {
		t.Fatal(err)
	}
	typ, msg, err := ws.ReadBytes()
	if err != nil {
		t.Fatalf("pong should not be an error: %v", err)
	}
	if typ != TypePong || string(msg) != "hb" {
		t.Fatalf("got (%d, %q)", typ, msg)
	}
}

// TestReadBytes_Close 验证收到 close 帧后回复并断开连接。
func TestReadBytes_Close(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	if err := writeClientFrame(client, 0x88, []byte{0x03, 0xe8}); err != nil { // 1000
		t.Fatal(err)
	}
	typ, msg, err := ws.ReadBytes()
	if err != ErrConnectClosed {
		t.Fatalf("err = %v, want ErrConnectClosed", err)
	}
	if typ != TypeClose {
		t.Fatalf("type = %d, want TypeClose", typ)
	}
	if len(msg) != 2 {
		t.Fatalf("close payload = %v", msg)
	}
	if ws.Conn != nil {
		t.Fatal("Conn should be nil after close")
	}
	// 服务端应回复 close 帧
	first, _, err := readServerFrame(client)
	if err != nil {
		t.Fatal(err)
	}
	if first != TypeClose {
		t.Fatalf("reply = %d, want TypeClose", first)
	}
}

// TestReadBytes_UnexpectedContinuation 验证孤立 continuation 帧报协议错误。
func TestReadBytes_UnexpectedContinuation(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	if err := writeClientFrame(client, 0x80, []byte("orphan")); err != nil {
		t.Fatal(err)
	}
	_, _, err := ws.ReadBytes()
	if err != ErrorProtocol {
		t.Fatalf("err = %v, want ErrorProtocol", err)
	}
}

// TestReadBytes_DataFrameInterruptsFragment 验证分片消息被新数据帧打断时报错。
func TestReadBytes_DataFrameInterruptsFragment(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	if err := writeClientFrame(client, 0x01, []byte("begin")); err != nil {
		t.Fatal(err)
	}
	if err := writeClientFrame(client, 0x01, []byte("again")); err != nil {
		t.Fatal(err)
	}
	_, _, err := ws.ReadBytes()
	if err != ErrorProtocol {
		t.Fatalf("err = %v, want ErrorProtocol", err)
	}
}

// TestReadBytes_ProtocolError 验证未知 opcode 报协议错误。
func TestReadBytes_ProtocolError(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	if err := writeClientFrame(client, 0x83, []byte("x")); err != nil { // opcode 3 未定义
		t.Fatal(err)
	}
	_, _, err := ws.ReadBytes()
	if err != ErrorProtocol {
		t.Fatalf("err = %v, want ErrorProtocol", err)
	}
}

// TestSendMessage_FrameBoundaries 验证各长度档位发送帧的编码正确性。
func TestSendMessage_FrameBoundaries(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	sizes := []int{0, 1, 125, 126, 65535, 65536}
	for _, size := range sizes {
		msg := bytes.Repeat([]byte("x"), size)
		if err := ws.SendMessage(msg, TypeMsg); err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		first, got, err := readServerFrame(client)
		if err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		if first != TypeMsg {
			t.Fatalf("size %d: first = %d", size, first)
		}
		if len(got) != size {
			t.Fatalf("size %d: got %d bytes", size, len(got))
		}
	}
}

// TestSendMessage_Concurrent 验证并发写时帧不会交错（配合 -race 检测）。
func TestSendMessage_Concurrent(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	const writers = 8
	const perWriter = 40
	const payloadSize = 100

	var wg sync.WaitGroup
	for g := 0; g < writers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			payload := bytes.Repeat([]byte{byte('A' + g)}, payloadSize)
			for i := 0; i < perWriter; i++ {
				if err := ws.SendMessage(payload, TypeMsg); err != nil {
					t.Errorf("writer %d: %v", g, err)
					return
				}
			}
		}(g)
	}

	// 读端逐帧验证：每帧必须是同一种字符组成的完整帧
	reader := bufio.NewReader(client)
	for received := 0; received < writers*perWriter; received++ {
		first, payload, err := readServerFrame(reader)
		if err != nil {
			t.Fatal(err)
		}
		if first != TypeMsg {
			t.Fatalf("first = %d, want TypeMsg", first)
		}
		if len(payload) != payloadSize {
			t.Fatalf("frame %d: len = %d, want %d (frames interleaved?)", received, len(payload), payloadSize)
		}
		for _, b := range payload {
			if b != payload[0] {
				t.Fatalf("frame %d: mixed payload (frames interleaved?)", received)
			}
		}
	}
	wg.Wait()
}

// TestMaxMessageSize 验证单帧消息超过上限时返回 ErrMessageTooLarge 并断开。
func TestMaxMessageSize(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	ws.SetMaxMessageSize(10)
	if err := writeClientFrame(client, TypeMsg, []byte("this is longer than ten")); err != nil {
		t.Fatal(err)
	}
	_, _, err := ws.ReadBytes()
	if err != ErrMessageTooLarge {
		t.Fatalf("err = %v, want ErrMessageTooLarge", err)
	}
	if ws.Conn != nil {
		t.Fatal("Conn should be closed after oversized message")
	}
}

// TestMaxMessageSize_Fragmented 验证分片重组后的总长超过上限时也会被拦截。
func TestMaxMessageSize_Fragmented(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	ws.SetMaxMessageSize(10)
	// 前两个分片共 10 字节，正好达到上限，第三个分片超限
	if err := writeClientFrame(client, 0x01, []byte("12345")); err != nil {
		t.Fatal(err)
	}
	if err := writeClientFrame(client, 0x00, []byte("67890")); err != nil {
		t.Fatal(err)
	}
	if err := writeClientFrame(client, 0x80, []byte("X")); err != nil {
		t.Fatal(err)
	}
	_, _, err := ws.ReadBytes()
	if err != ErrMessageTooLarge {
		t.Fatalf("err = %v, want ErrMessageTooLarge", err)
	}
}

// TestMaxMessageSize_Disabled 验证上限恰好等于消息长度时不会被拒绝。
func TestMaxMessageSize_Disabled(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	ws.SetMaxMessageSize(4)
	if err := writeClientFrame(client, TypeMsg, []byte("abcd")); err != nil {
		t.Fatal(err)
	}
	_, msg, err := ws.ReadBytes()
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if string(msg) != "abcd" {
		t.Fatalf("msg = %q", msg)
	}
}

// TestClose 验证 Close 会发送 close 帧并关闭连接。
func TestClose(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	if err := ws.Close(); err != nil {
		t.Fatal(err)
	}
	if ws.Conn != nil {
		t.Fatal("Conn should be nil after Close")
	}
	first, _, err := readServerFrame(client)
	if err != nil {
		t.Fatal(err)
	}
	if first != TypeClose {
		t.Fatalf("first = %d, want TypeClose", first)
	}
	// 再次 Close 返回 ErrConnectClosed
	if err := ws.Close(); err != ErrConnectClosed {
		t.Fatalf("second close err = %v, want ErrConnectClosed", err)
	}
	// 连接关闭后发送失败
	if err := ws.SendMessage([]byte("x"), TypeMsg); err != ErrConnectClosed {
		t.Fatalf("send after close err = %v, want ErrConnectClosed", err)
	}
}

// TestSetReadDeadline 验证读超时会返回超时类型的 net.Error。
func TestSetReadDeadline(t *testing.T) {
	ws, client := newTCPWsPair(t)
	defer client.Close()

	if err := ws.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	_, _, err := ws.ReadBytes()
	if err == nil {
		t.Fatal("expected timeout error")
	}
	ne, ok := err.(net.Error)
	if !ok || !ne.Timeout() {
		t.Fatalf("err = %v, want timeout net.Error", err)
	}
}

// fakeHijacker 实现了 http.Hijacker 的测试用 ResponseWriter。
type fakeHijacker struct {
	header http.Header
	pre    []byte   // 模拟客户端在握手前发送的数据
	server net.Conn // 劫持给服务器的一端
	client net.Conn // 模拟客户端的一端
}

func (f *fakeHijacker) Header() http.Header { return f.header }

func (f *fakeHijacker) Write(b []byte) (int, error) { return len(b), nil }

func (f *fakeHijacker) WriteHeader(int) {}

func (f *fakeHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	server, client := net.Pipe()
	f.server, f.client = server, client
	var src io.Reader = server
	if len(f.pre) > 0 {
		src = io.MultiReader(bytes.NewReader(f.pre), server)
	}
	br := bufio.NewReader(src)
	if len(f.pre) > 0 {
		br.Peek(len(f.pre)) // 确保数据已经进入缓冲
	}
	return server, bufio.NewReadWriter(br, bufio.NewWriter(server)), nil
}

// TestUpgradeWebSocket_BufferedData 验证握手前有数据时返回错误且不泄漏连接。
func TestUpgradeWebSocket_BufferedData(t *testing.T) {
	rw := &fakeHijacker{
		header: http.Header{},
		pre:    []byte("early data"),
	}
	h := http.Header{}
	h.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(make([]byte, 16)))
	r := &http.Request{Header: h}
	_, err := UpgradeWebSocket(rw, r)
	if err != ErrorHandshake {
		t.Fatalf("err = %v, want ErrorHandshake", err)
	}
	// 连接应被关闭：客户端继续写应当失败
	rw.client.SetDeadline(time.Now().Add(100 * time.Millisecond))
	if _, err := rw.client.Write([]byte("ping")); err == nil {
		t.Fatal("connection should have been closed, write succeeded")
	}
}

// TestUpgradeWebSocket_MissingKey 验证缺少 Sec-WebSocket-Key 时的错误。
func TestUpgradeWebSocket_MissingKey(t *testing.T) {
	rw := &fakeHijacker{header: http.Header{}}
	r := &http.Request{Header: http.Header{}}
	_, err := UpgradeWebSocket(rw, r)
	if err != ErrorNoWebsocketKey {
		t.Fatalf("err = %v, want ErrorNoWebsocketKey", err)
	}
}

// TestSecureUpgradeWebSocket 验证安全升级的 Origin 校验与消息大小限制。
func TestSecureUpgradeWebSocket(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := SecureUpgradeWebSocket(w, r, &WebSocketSecurityConfig{
			AllowedOrigins: []string{"^http://localhost$"},
			MaxMessageSize: 8,
		})
		if err != nil {
			t.Errorf("secure upgrade: %v", err)
			return
		}
		_, _, err = ws.ReadBytes()
		if err != ErrMessageTooLarge {
			t.Errorf("read err = %v, want ErrMessageTooLarge", err)
		}
	}))
	defer srv.Close()

	addr := srv.Listener.Addr().String()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	key := base64.StdEncoding.EncodeToString(make([]byte, 16))
	fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Origin: http://localhost\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", addr, key)

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	// 发送超过限制的消息
	if err := writeClientFrame(conn, TypeMsg, []byte("this message is way too long")); err != nil {
		t.Fatal(err)
	}
}

// TestSecureUpgradeWebSocket_RejectOrigin 验证不允许的 Origin 会被拒绝。
func TestSecureUpgradeWebSocket_RejectOrigin(t *testing.T) {
	rw := &fakeHijacker{header: http.Header{}}
	r := &http.Request{Header: http.Header{
		"Sec-WebSocket-Key": {base64.StdEncoding.EncodeToString(make([]byte, 16))},
		"Origin":            {"http://evil.example.com"},
	}}
	_, err := SecureUpgradeWebSocket(rw, r, &WebSocketSecurityConfig{
		AllowedOrigins: []string{"^http://good\\.example\\.com$"},
	})
	if err == nil {
		t.Fatal("expected origin rejection error")
	}
}
