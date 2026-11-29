package xmux

import (
	"bytes"
	"io"
	"net"
	"testing"
)

// benchWsPair 构造一对回环连接，读端由 io.Copy 消费。
func benchWsPair(b *testing.B) (*BaseWs, net.Conn) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer l.Close()
	ch := make(chan net.Conn, 1)
	go func() {
		c, _ := l.Accept()
		ch <- c
	}()
	client, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		b.Fatal(err)
	}
	server := <-ch
	// 丢弃所有服务端响应，避免写缓冲堆积
	go io.Copy(io.Discard, client)
	return &BaseWs{Conn: server}, client
}

// BenchmarkSendMessage 基准：发送小消息的耗时（含帧头编码与写锁）。
func BenchmarkSendMessage(b *testing.B) {
	ws, client := benchWsPair(b)
	defer client.Close()
	defer ws.Close()
	msg := []byte("hello websocket benchmark")
	b.SetBytes(int64(len(msg)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := ws.SendMessage(msg, TypeMsg); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSendMessageLarge 基准：发送 64KB 消息（走 16 位扩展长度路径）。
func BenchmarkSendMessageLarge(b *testing.B) {
	ws, client := benchWsPair(b)
	defer client.Close()
	defer ws.Close()
	msg := bytes.Repeat([]byte("z"), 64<<10)
	b.SetBytes(int64(len(msg)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := ws.SendMessage(msg, TypeMsg); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkReadBytes 基准：读取小消息的耗时（含解帧、解掩码）。
func BenchmarkReadBytes(b *testing.B) {
	ws, client := newTCPWsPairB(b)
	defer client.Close()
	defer ws.Close()
	msg := []byte("hello websocket benchmark")
	b.SetBytes(int64(len(msg)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if err := writeClientFrame(client, TypeMsg, msg); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		if _, _, err := ws.ReadBytes(); err != nil {
			b.Fatal(err)
		}
	}
}

// newTCPWsPairB 是 newTCPWsPair 的 benchmark 版本。
func newTCPWsPairB(b *testing.B) (*BaseWs, net.Conn) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer l.Close()
	ch := make(chan net.Conn, 1)
	go func() {
		c, _ := l.Accept()
		ch <- c
	}()
	client, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		b.Fatal(err)
	}
	return &BaseWs{Conn: <-ch}, client
}
