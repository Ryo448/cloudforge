package supervisor

import (
	"bufio"
	"bytes"
	"cloudforge/core/internal/model"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	logQueueCapacity = 4096
	logBatchSize     = 128
	logBatchWindow   = 50 * time.Millisecond
	logMaxFileBytes  = 2 * 1024 * 1024
)

type Logbook struct {
	mu           sync.Mutex
	cond         *sync.Cond
	path         string
	lines        []model.Log
	seq          uint64
	queue        chan []byte
	wakeCh       chan struct{}
	size         int64
	sizeKnown    bool
	writerActive bool
	removing     bool
	closed       bool
}

func NewLogbook(dir, id string) *Logbook {
	_ = os.MkdirAll(dir, 0700)
	b := &Logbook{
		path:   filepath.Join(dir, id+".jsonl"),
		lines:  []model.Log{},
		queue:  make(chan []byte, logQueueCapacity),
		wakeCh: make(chan struct{}, 1),
	}
	b.cond = sync.NewCond(&b.mu)
	if f, e := os.Open(b.path); e == nil {
		if info, err := f.Stat(); err == nil {
			b.size = info.Size()
			b.sizeKnown = true
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 4096), 1024*1024)
		for scanner.Scan() {
			var l model.Log
			if json.Unmarshal(scanner.Bytes(), &l) == nil {
				b.lines = append(b.lines, l)
				if l.Seq > b.seq {
					b.seq = l.Seq
				}
			}
		}
		f.Close()
		if len(b.lines) > 1000 {
			b.lines = b.lines[len(b.lines)-1000:]
		}
	} else if errors.Is(e, os.ErrNotExist) {
		b.size = 0
		b.sizeKnown = true
	}
	return b
}

func (b *Logbook) Add(stream, message string) {
	if len(message) > 16384 {
		message = message[:16384] + " [mensagem truncada]"
	}
	now := time.Now().UTC()

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.seq++
	l := model.Log{Seq: b.seq, Time: now, Stream: stream, Message: message}
	b.lines = append(b.lines, l)
	if len(b.lines) > 1000 {
		b.lines = b.lines[len(b.lines)-1000:]
	}
	total := 0
	for i := len(b.lines) - 1; i >= 0; i-- {
		total += len(b.lines[i].Message)
		if total > 1024*1024 {
			b.lines = b.lines[i+1:]
			break
		}
	}
	if b.removing {
		b.mu.Unlock()
		return
	}
	if data, err := json.Marshal(l); err == nil {
		data = append(data, '\n')
		select {
		case b.queue <- data:
			if !b.writerActive {
				b.writerActive = true
				go b.writeLoop()
			}
		default:
			// Drop disk write under extreme flood so stdout/stderr pipes never stall.
		}
	}
	b.mu.Unlock()
}

func (b *Logbook) Lines() []model.Log {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]model.Log{}, b.lines...)
}

// Flush drains all currently queued lines to disk and waits for the writer to become idle.
func (b *Logbook) Flush() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.waitForDrainLocked()
}

// Close flushes pending lines to disk, stops the writer, and rejects subsequent writes.
func (b *Logbook) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	b.waitForDrainLocked()
}

func (b *Logbook) waitForDrainLocked() {
	for b.writerActive || len(b.queue) > 0 {
		if !b.writerActive && len(b.queue) > 0 {
			b.writerActive = true
			go b.writeLoop()
		}
		select {
		case b.wakeCh <- struct{}{}:
		default:
		}
		b.cond.Wait()
	}
}

func (b *Logbook) Remove() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.removing = true
	for {
		select {
		case <-b.queue:
		default:
			goto drained
		}
	}
drained:
	for b.writerActive {
		select {
		case b.wakeCh <- struct{}{}:
		default:
		}
		b.cond.Wait()
	}
	for _, path := range []string{b.path + ".1", b.path} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			b.sizeKnown = false
			b.removing = false
			return err
		}
	}
	b.lines = nil
	b.size = 0
	b.sizeKnown = true
	b.removing = false
	return nil
}

func (b *Logbook) writeLoop() {
	for {
		b.mu.Lock()
		if b.removing {
			b.finishWriterLocked()
			b.mu.Unlock()
			return
		}
		var first []byte
		select {
		case first = <-b.queue:
		default:
			b.finishWriterLocked()
			b.mu.Unlock()
			return
		}
		b.mu.Unlock()

		batch := make([][]byte, 1, logBatchSize)
		batch[0] = first

	fastDrain:
		for len(batch) < logBatchSize {
			select {
			case item := <-b.queue:
				batch = append(batch, item)
			default:
				break fastDrain
			}
		}

		if len(batch) < logBatchSize {
			timer := time.NewTimer(logBatchWindow)
		waitDrain:
			for len(batch) < logBatchSize {
				select {
				case item := <-b.queue:
					batch = append(batch, item)
				case <-b.wakeCh:
					for len(batch) < logBatchSize {
						select {
						case item := <-b.queue:
							batch = append(batch, item)
						default:
							break waitDrain
						}
					}
					break waitDrain
				case <-timer.C:
					break waitDrain
				}
			}
			timer.Stop()
		}

		b.mu.Lock()
		removing := b.removing
		b.mu.Unlock()
		if removing {
			b.mu.Lock()
			b.finishWriterLocked()
			b.mu.Unlock()
			return
		}

		b.writeBatch(batch)
	}
}

func (b *Logbook) finishWriterLocked() {
	select {
	case <-b.wakeCh:
	default:
	}
	b.writerActive = false
	b.cond.Broadcast()
}

func (b *Logbook) writeBatch(batch [][]byte) {
	if !b.sizeKnown {
		if info, err := os.Stat(b.path); err == nil {
			b.size = info.Size()
		} else {
			b.size = 0
		}
		b.sizeKnown = true
	}
	if b.size > logMaxFileBytes {
		_ = os.Remove(b.path + ".1")
		if err := os.Rename(b.path, b.path+".1"); err == nil || errors.Is(err, os.ErrNotExist) {
			b.size = 0
		}
	}
	var buf bytes.Buffer
	for _, line := range batch {
		buf.Write(line)
	}
	f, err := os.OpenFile(b.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	n, _ := f.Write(buf.Bytes())
	_ = f.Close()
	b.size += int64(n)
}
