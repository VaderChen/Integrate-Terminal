package session

import (
	"strings"
	"sync"

	"IntegTERM/internal/transport"
)

// transferSlots 限制整個傳輸同時處理的檔案數；傳輸協定不支援並行時傳回 nil，依序處理。
func transferSlots(client transport.Client) chan struct{} {
	if parallel, ok := client.(interface{ ParallelFiles() int }); ok {
		if limit := parallel.ParallelFiles(); limit > 1 {
			return make(chan struct{}, limit)
		}
	}
	return nil
}

// fileBatch 並行處理同一目錄的檔案，並保留第一個錯誤。只有檔案占用名額，
// 目錄由呼叫端走訪，因此巢狀目錄共用名額也不會互相等待。
type fileBatch struct {
	slots   chan struct{}
	group   sync.WaitGroup
	targets map[string]struct{}
	mu      sync.Mutex
	err     error
}

// add 等待名額後開始工作；已有工作失敗時不再開始新的工作，並傳回該錯誤。
// name 是目的地檔名。不同來源的同名檔案會寫入同一個目標，必須等前一個完成，
// 維持後者覆蓋前者的結果；目的地可能不區分大小寫，因此忽略大小寫比對。
func (b *fileBatch) add(name string, task func() error) error {
	if b.slots != nil {
		key := strings.ToLower(name)
		if _, repeated := b.targets[key]; repeated {
			b.group.Wait()
			clear(b.targets)
		} else if b.targets == nil {
			b.targets = make(map[string]struct{})
		}
		b.targets[key] = struct{}{}
	}
	return b.start(task)
}

// start 與 add 相同，但不檢查目的地；用於彼此不會寫入同一個目標的工作。
func (b *fileBatch) start(task func() error) error {
	if b.slots == nil {
		b.record(task())
		return b.failure()
	}
	b.slots <- struct{}{}
	if err := b.failure(); err != nil {
		<-b.slots
		return err
	}
	b.group.Go(func() {
		defer func() { <-b.slots }()
		b.record(task())
	})
	return nil
}

// wait 等待已開始的工作結束。即使走訪提早失敗也必須呼叫，避免工作仍在使用已關閉的目的地。
func (b *fileBatch) wait(err error) error {
	b.group.Wait()
	if err != nil {
		return err
	}
	return b.failure()
}

func (b *fileBatch) record(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err == nil {
		b.err = err
	}
}

func (b *fileBatch) failure() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}
