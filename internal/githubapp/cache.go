package githubapp

import (
	"container/list"
	"sync"
)

// 列表查询的时间窗口不断移动，完整 URL 可能每轮都不同。限定驻留的页数和
// 内容大小，在压力下优先保留反复命中的页面。淘汰只会导致下次重新发出 GET。
const (
	maxETagPages = 256
	maxETagBytes = 16 << 20
)

type etagEntry struct {
	url, etag, link string
	body            []byte // 与 link 一起复用，304 仍能翻页
}

func (e etagEntry) size() int { return len(e.url) + len(e.etag) + len(e.link) + cap(e.body) }

type etagCache struct {
	mu     sync.Mutex
	pages  map[string]*list.Element
	recent list.List
	bytes  int
}

func (c *etagCache) get(url string) etagEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem := c.pages[url]; elem != nil {
		c.recent.MoveToFront(elem)
		return elem.Value.(etagEntry)
	}
	return etagEntry{}
}

// put 同 URL 的 200 响应没有 ETag 时也应使旧条目失效。
func (c *etagCache) put(e etagEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old := c.pages[e.url]; old != nil {
		c.remove(old)
	}
	if e.etag == "" || e.size() > maxETagBytes {
		return
	}
	if c.pages == nil {
		c.pages = make(map[string]*list.Element)
	}
	c.pages[e.url] = c.recent.PushFront(e)
	c.bytes += e.size()
	for c.bytes > maxETagBytes || c.recent.Len() > maxETagPages {
		c.remove(c.recent.Back())
	}
}

func (c *etagCache) remove(elem *list.Element) {
	old := c.recent.Remove(elem).(etagEntry)
	delete(c.pages, old.url)
	c.bytes -= old.size()
}
