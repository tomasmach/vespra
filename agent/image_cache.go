package agent

import (
	"encoding/base64"
	"net/http"
	"slices"
	"strings"
	"sync"
)

// maxCachedImageBytes bounds the images kept in memory for all channels together.
const maxCachedImageBytes = 64 << 20

type cachedImage struct {
	key     string
	dataURL string
}

// imageCache keeps recently used images as base64 data URLs, so a turn does not
// download again what an earlier turn already has. All channel agents share one.
type imageCache struct {
	mu     sync.Mutex
	images []cachedImage // least recently used first
	size   int           // bytes of all data URLs in images
}

func (c *imageCache) get(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	i := slices.IndexFunc(c.images, func(img cachedImage) bool { return img.key == key })
	if i < 0 {
		return "", false
	}
	img := c.images[i]
	c.images = append(slices.Delete(c.images, i, i+1), img)
	return img.dataURL, true
}

func (c *imageCache) add(key, dataURL string) {
	if len(dataURL) > maxCachedImageBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if slices.ContainsFunc(c.images, func(img cachedImage) bool { return img.key == key }) {
		return // another channel downloaded it at the same time
	}
	c.images = append(c.images, cachedImage{key: key, dataURL: dataURL})
	c.size += len(dataURL)
	for c.size > maxCachedImageBytes {
		c.size -= len(c.images[0].dataURL)
		c.images = slices.Delete(c.images, 0, 1)
	}
}

const sniffedBase64Bytes = 684 // the 512 bytes http.DetectContentType looks at

// holdsImage reports whether the content of dataURL is an image, whatever type
// it declares. An error page served as an image must be downloaded again.
func holdsImage(dataURL string) bool {
	_, payload, _ := strings.Cut(dataURL, ",")
	head, err := base64.StdEncoding.DecodeString(payload[:min(len(payload), sniffedBase64Bytes)])
	return err == nil && strings.HasPrefix(http.DetectContentType(head), "image/")
}
