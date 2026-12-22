package fastcheck

import (
	"context"
	"fmt"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/otel/metric/noop"
)

func TestFilter(t *testing.T) {
	ctx := context.TODO()

	lru, err := NewLRUCacheFilter(2, "test", noop.NewMeterProvider())
	assert.NoError(t, err)
	assert.NotNil(t, lru)
	oppo, err := NewOppoBloomFilter(2, "test", noop.NewMeterProvider())
	assert.NoError(t, err)
	assert.NotNil(t, oppo)

	twentyNineID := []byte{27, 28, 29}
	thirtyID := []byte{27, 28, 30}
	thirtyThreeID := []byte{27, 28, 33}
	// the last 2 byte arrays have the same hash value

	assert.False(t, lru.Contains(ctx, twentyNineID))
	assert.False(t, oppo.Contains(ctx, twentyNineID))
	lru.Add(ctx, twentyNineID)
	oppo.Add(ctx, twentyNineID)
	assert.True(t, lru.Contains(ctx, twentyNineID))
	assert.True(t, oppo.Contains(ctx, twentyNineID))

	assert.False(t, lru.Contains(ctx, thirtyID))
	assert.False(t, oppo.Contains(ctx, thirtyID))

	assert.False(t, lru.Contains(ctx, thirtyThreeID))
	assert.False(t, oppo.Contains(ctx, thirtyThreeID))

	// Now that they have the same hash value
	lru.Add(ctx, thirtyID)
	oppo.Add(ctx, thirtyID)
	assert.True(t, lru.Contains(ctx, thirtyID))
	assert.True(t, oppo.Contains(ctx, thirtyID))
	// LRU should not contain it and oppo should also return false
	assert.False(t, lru.Contains(ctx, thirtyThreeID))
	assert.False(t, oppo.Contains(ctx, thirtyThreeID))

	lru.Add(ctx, thirtyThreeID)
	oppo.Add(ctx, thirtyThreeID)

	// LRU will evict first entered, while oppo will evict matching hash
	assert.True(t, lru.Contains(ctx, thirtyID))
	assert.False(t, oppo.Contains(ctx, thirtyID))

}

func TestFilterRemove(t *testing.T) {
	ctx := context.Background()
	lru, err := NewLRUCacheFilter(2, "test", noop.NewMeterProvider())
	assert.NoError(t, err)
	oppo, err := NewOppoBloomFilter(1, "test", noop.NewMeterProvider())
	assert.NoError(t, err)
	for name, filter := range map[string]Filter{"lru": lru, "oppo": oppo} {
		t.Run(name, func(t *testing.T) {
			id, other := []byte("id"), []byte("other")
			assert.False(t, filter.Remove(ctx, id))
			filter.Add(ctx, id)
			assert.True(t, filter.Remove(ctx, id))
			assert.False(t, filter.Contains(ctx, id))
			assert.False(t, filter.Remove(ctx, id))
			filter.Add(ctx, other)
			assert.False(t, filter.Remove(ctx, id))
			assert.True(t, filter.Contains(ctx, other), "removing a missing ID must preserve a colliding ID")
			filter.Add(ctx, id)
			assert.True(t, filter.Contains(ctx, id))
			assert.True(t, filter.Remove(ctx, id))
		})
	}
}

func TestSizeRounding(t *testing.T) {
	f, _ := NewOppoBloomFilter(3, "test", noop.NewMeterProvider())
	if len(f.array) != 4 {
		t.Errorf("3 should round to 4")
	}
	f, _ = NewOppoBloomFilter(4, "test", noop.NewMeterProvider())
	if len(f.array) != 4 {
		t.Errorf("4 should round to 4")
	}
	f, _ = NewOppoBloomFilter(129, "test", noop.NewMeterProvider())
	if len(f.array) != 256 {
		t.Errorf("129 should round to 256")
	}
}

func TestOppoBloomFilterUsesWholeArray(t *testing.T) {
	ctx := context.Background()
	size := 1 << 20
	f, err := NewOppoBloomFilter(size, "test", noop.NewMeterProvider())
	assert.NoError(t, err)

	ids := make([][]byte, 0, 2000)
	upperHalf := 0
	for i := 0; i < cap(ids); i++ {
		id := []byte(fmt.Sprintf("namespace/run-%d/action-%d", i, i))
		ids = append(ids, id)
		if int(f.getIndex(id)) >= size/2 {
			upperHalf++
		}
		f.Add(ctx, id)
	}
	assert.Greater(t, upperHalf, len(ids)/4, "indexes must spread over the whole filter, not only its first slots")

	evicted := 0
	for _, id := range ids {
		if !f.Contains(ctx, id) {
			evicted++
		}
	}
	assert.LessOrEqual(t, evicted, len(ids)/100, "a filter with %d slots must keep nearly all of %d ids", size, len(ids))
}

func TestTooLargeSize(t *testing.T) {
	size := (1 << 30) + 1
	f, err := NewOppoBloomFilter(size, "test", noop.NewMeterProvider())
	if err != ErrSizeTooLarge {
		t.Errorf("did not error out on a too-large filter size")
	}
	if f != nil {
		t.Errorf("did not return nil on a too-large filter size")
	}
}

func TestTooSmallSize(t *testing.T) {
	f, err := NewOppoBloomFilter(0, "test", noop.NewMeterProvider())
	if err != ErrSizeTooSmall {
		t.Errorf("did not error out on a too small filter size")
	}
	if f != nil {
		t.Errorf("did not return nil on a too small filter size")
	}
}

const letterBytes = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
const (
	letterIdxBits = 6                    // 6 bits to represent a letter index
	letterIdxMask = 1<<letterIdxBits - 1 // All 1-bits, as many as letterIdxBits
	letterIdxMax  = 63 / letterIdxBits   // # of letter indices fitting in 63 bits
)

func RandBytesGenerator(n int) []byte {
	b := make([]byte, n)
	// A rand.Int63() generates 63 random bits, enough for letterIdxMax letters!
	for i, cache, remain := n-1, rand.Int63(), letterIdxMax; i >= 0; { //nolint:gosec
		if remain == 0 {
			cache, remain = rand.Int63(), letterIdxMax //nolint:gosec
		}
		if idx := int(cache & letterIdxMask); idx < len(letterBytes) {
			b[i] = letterBytes[idx]
			i--
		}
		cache >>= letterIdxBits
		remain--
	}

	return b
}

// RandBytesSliceGenerator generates a slice of size m with random bytes of size n
func RandBytesSliceGenerator(n int, m int) [][]byte {
	byteSlice := make([][]byte, 0, m)
	for i := 0; i < m; i++ {
		byteSlice = append(byteSlice, RandBytesGenerator(n))
	}
	return byteSlice
}

func benchmarkFilter(b *testing.B, ids [][]byte, f func(context.Context, []byte) bool, parallelism int) {
	ctx := context.TODO()
	b.SetParallelism(parallelism)
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		index := 0
		for pb.Next() {
			index = (index + 1) % len(ids)
			f(ctx, ids[index])
		}
	})
}

func BenchmarkFilter(b *testing.B) {
	parallelism := 10
	cacheSize := 5000

	bf, err := NewOppoBloomFilter(cacheSize, "test", noop.NewMeterProvider())
	assert.NoError(b, err)
	lf, err := NewLRUCacheFilter(cacheSize, "test", noop.NewMeterProvider())
	assert.NoError(b, err)
	ids := RandBytesSliceGenerator(100, 100000)

	b.Run("oppoFilterContainsBenchmark", func(b *testing.B) {
		benchmarkFilter(b, ids, bf.Contains, parallelism)
	})

	b.Run("oppoFilterAddBenchmark", func(b *testing.B) {
		benchmarkFilter(b, ids, bf.Add, parallelism)
	})

	b.Run("lruCacheContainsBenchmark", func(b *testing.B) {
		benchmarkFilter(b, ids, lf.Contains, parallelism)
	})

	b.Run("lruCacheAddBenchmark", func(b *testing.B) {
		benchmarkFilter(b, ids, lf.Add, parallelism)
	})
}
