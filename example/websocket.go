package main

import (
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/hyahm/xmux"
)

type client struct {
	msg string
	c   *xmux.BaseWs
}

var msgchan chan client
var wsmu sync.RWMutex
var ps map[*xmux.BaseWs]byte

func sendMsg() {
	for {
		c := <-msgchan
		wsmu.RLock()
		for p := range ps {
			if c.c == p {
				// 不发给自己
				continue
			}
			log.Println(c.msg)
			// 发送的msg的长度不能超过 1<<31, 否则掉内容， 建议分包
			p.SendMessage([]byte(c.msg), ps[p])
		}
		wsmu.RUnlock()
	}
}

func ws(w http.ResponseWriter, r *http.Request) {
	websocket, err := xmux.UpgradeWebSocket(w, r)
	if err != nil {
		w.Write([]byte(err.Error()))
		return
	}
	// 限制单条消息最大 64KB，防止恶意客户端发送超大消息
	websocket.SetMaxMessageSize(64 << 10)
	// defer 关闭连接（会通知对端）并清理注册表
	defer func() {
		wsmu.Lock()
		delete(ps, websocket)
		wsmu.Unlock()
		websocket.Close()
	}()

	websocket.SendMessage([]byte("hello"), xmux.TypeMsg)
	wsmu.Lock()
	ps[websocket] = xmux.TypeMsg
	wsmu.Unlock()
	// 心跳：服务端定时发 ping，浏览器会自动回 pong；
	// 若两分钟没有任何响应（读超时），读循环会以超时错误退出
	websocket.SetReadDeadline(time.Now().Add(2 * time.Minute))
	tt := time.NewTicker(time.Second * 2)
	defer tt.Stop()
	go func() {
		for range tt.C {
			// SendMessage 并发安全，可以和主循环同时调用
			if err := websocket.Ping([]byte("hb")); err != nil {
				return
			}
		}
	}()
	for {
		msgType, msg, err := websocket.ReadMessage()
		if err != nil {
			// 连接断开、读超时或消息超限都会走到这里
			log.Println(err.Error())
			return
		}
		websocket.SendMessage([]byte(msg+r.RemoteAddr), msgType)
		ps[websocket] = msgType
		c := client{
			msg: msg,
			c:   websocket,
		}
		msgchan <- c
	}
}

func main() {
	router := xmux.NewRouter()
	wsmu = sync.RWMutex{}
	msgchan = make(chan client, 100)
	ps = make(map[*xmux.BaseWs]byte)
	router.SetHeader("Access-Control-Allow-Origin", "*")
	router.Get("/{int:uid}", ws)

	go sendMsg()
	if err := http.ListenAndServe(":8888", router); err != nil {
		log.Fatal(err)
	}

}
