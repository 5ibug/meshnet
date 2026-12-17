package relay

import "testing"

// 待发送队列按字节限界：大帧不能把 512 个槽位都占满（那样每条连接要 32MB）。
func TestEnqueueByteBound(t *testing.T) {
	s := &Server{}
	c := &sclient{out: make(chan []byte, sendQueueLen), done: make(chan struct{})}
	frame := make([]byte, 64<<10)
	for i := 0; i < sendQueueLen; i++ {
		s.enqueue(c, frame)
	}
	if got := len(c.out) * len(frame); got > maxQueueBytes {
		t.Fatalf("队列中积压了 %d 字节，超过上限 %d", got, maxQueueBytes)
	}
	if c.queued.Load() != int64(len(c.out)*len(frame)) {
		t.Fatalf("字节计数 %d 与队列内容 %d 不一致", c.queued.Load(), len(c.out)*len(frame))
	}
	// 取走后计数归零，小帧可以继续入队
	for len(c.out) > 0 {
		f := <-c.out
		c.queued.Add(-int64(len(f)))
	}
	s.enqueue(c, make([]byte, 100))
	if len(c.out) != 1 {
		t.Fatal("队列清空后应能继续入队")
	}
}
