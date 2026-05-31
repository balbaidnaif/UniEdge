package cache

import (
	"os"
	"path/filepath"
)

type Cache struct {
	dir string
}

func New(dir string) *Cache {
	return &Cache{dir: dir}
}

func (c *Cache) Path(image string) string {
	return filepath.Join(c.dir, image)
}

func (c *Cache) Has(image string) bool {
	info, err := os.Stat(c.Path(image))
	if err != nil {
		return false
	}
	return info.Mode().IsRegular()
}

func (c *Cache) Dir() string {
	return c.dir
}
