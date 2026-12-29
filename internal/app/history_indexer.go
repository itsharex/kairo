package app

import (
	"context"
	"image"
	"strings"
	"sync"
	"time"

	"github.com/xkrfer/kairo/internal/bridge"
	clip "github.com/xkrfer/kairo/internal/clipboard"
)

const (
	screenshotIndexMaxEdge     = 1600
	screenshotIndexQueueCap    = 128
	screenshotBackfillLimit    = 100
	screenshotBackfillDelay    = 5 * time.Second
	screenshotIndexPaceDelay   = 150 * time.Millisecond
)

type imageTextIndexer struct {
	store     *clip.Store
	recognize func(context.Context, *image.NRGBA) (bridge.OCRResult, error)
	onIndexed func()

	mu      sync.Mutex
	queued  map[string]struct{}
	ch      chan string
	started bool
}

func newImageTextIndexer(store *clip.Store, recognize func(context.Context, *image.NRGBA) (bridge.OCRResult, error), onIndexed func()) *imageTextIndexer {
	if recognize == nil {
		recognize = bridge.RecognizeImage
	}
	return &imageTextIndexer{
		store:     store,
		recognize: recognize,
		onIndexed: onIndexed,
		queued:    make(map[string]struct{}),
		ch:        make(chan string, screenshotIndexQueueCap),
	}
}

func (idx *imageTextIndexer) Start(ctx context.Context) {
	if idx == nil || idx.store == nil || ctx == nil {
		return
	}
	idx.mu.Lock()
	if idx.started {
		idx.mu.Unlock()
		return
	}
	idx.started = true
	idx.mu.Unlock()

	go idx.run(ctx)
	go func() {
		timer := time.NewTimer(screenshotBackfillDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		for _, id := range idx.store.PendingImageIndexIDs(screenshotBackfillLimit) {
			idx.Enqueue(id)
		}
	}()
}

func (idx *imageTextIndexer) Enqueue(id string) {
	if idx == nil || id == "" {
		return
	}
	idx.mu.Lock()
	if _, exists := idx.queued[id]; exists {
		idx.mu.Unlock()
		return
	}
	idx.queued[id] = struct{}{}
	idx.mu.Unlock()

	select {
	case idx.ch <- id:
	default:
		idx.mu.Lock()
		delete(idx.queued, id)
		idx.mu.Unlock()
	}
}

func (idx *imageTextIndexer) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-idx.ch:
			idx.processOne(ctx, id)
			idx.mu.Lock()
			delete(idx.queued, id)
			idx.mu.Unlock()

			// Pace background indexing so backfill never competes with foreground interaction.
			timer := time.NewTimer(screenshotIndexPaceDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

func (idx *imageTextIndexer) processOne(ctx context.Context, id string) {
	entry, ok := idx.store.Entry(id)
	if !ok || entry.Kind != clip.KindImage || entry.TextIndexed || entry.BlobHash == "" {
		return
	}
	img := idx.store.ImageScaled(entry.BlobHash, screenshotIndexMaxEdge)
	if img == nil || img.Rect.Empty() {
		return
	}
	res, err := idx.recognize(ctx, img)
	if err != nil || ctx.Err() != nil {
		return
	}
	text := strings.TrimSpace(formatOCRText(res))
	if idx.store.SetIndexedText(id, text) && text != "" && idx.onIndexed != nil {
		idx.onIndexed()
	}
}
