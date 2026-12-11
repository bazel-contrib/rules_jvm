package sorted_multiset

import (
	"cmp"
	"maps"
	"slices"

	"github.com/bazel-contrib/rules_jvm/java/gazelle/private/sorted_set"
	"github.com/google/btree"
)

type SortedMultiSet[K cmp.Ordered, V any] struct {
	ms              map[K]*sorted_set.SortedSet[V]
	valueSetCreator func() *sorted_set.SortedSet[V]
}

func NewSortedMultiSet[K cmp.Ordered, V btree.Ordered]() *SortedMultiSet[K, V] {
	return &SortedMultiSet[K, V]{
		ms: make(map[K]*sorted_set.SortedSet[V]),
		valueSetCreator: func() *sorted_set.SortedSet[V] {
			return sorted_set.NewSortedSet([]V{})
		},
	}
}

func NewSortedMultiSetFn[K cmp.Ordered, V any](less btree.LessFunc[V]) *SortedMultiSet[K, V] {
	return &SortedMultiSet[K, V]{
		ms: make(map[K]*sorted_set.SortedSet[V]),
		valueSetCreator: func() *sorted_set.SortedSet[V] {
			return sorted_set.NewSortedSetFn([]V{}, less)
		},
	}
}

func (s *SortedMultiSet[K, V]) Add(key K, value V) {
	values, ok := s.ms[key]
	if !ok {
		values = s.valueSetCreator()
		s.ms[key] = values
	}
	values.Add(value)
}

func (s *SortedMultiSet[K, V]) Keys() []K {
	if s == nil {
		return nil
	}

	return slices.Sorted(maps.Keys(s.ms))
}

func (s *SortedMultiSet[K, V]) Values(key K) *sorted_set.SortedSet[V] {
	if s == nil {
		return nil
	}

	return s.ms[key]
}

func (s *SortedMultiSet[K, V]) SortedValues(key K) []V {
	if s == nil {
		return nil
	}

	return s.ms[key].SortedSlice()
}
