package expr

import (
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/common/types/traits"
)

// Signals holds the JSON values received so far. A signal that has not yet
// arrived is unknown in an expression, including after other signals arrive.
type Signals map[string]any

// Use the Indexer/FieldTester pair so a presence test can distinguish an
// absent signal from an explicitly delivered JSON null.
type signalFields interface {
	ref.Val
	traits.Container
	traits.Iterable
	traits.Sizer
}

type signalMap struct {
	signalFields
	values traits.Mapper
}

func (s Signals) celValue() signalMap {
	m := types.NewDynamicMap(types.DefaultTypeAdapter, map[string]any(s))
	return signalMap{signalFields: m, values: m}
}

func (s signalMap) IsSet(key ref.Val) ref.Val { return s.Contains(key) }

func (s signalMap) Get(key ref.Val) ref.Val {
	v, found := s.values.Find(key)
	if found || v != nil {
		return v
	}
	name, ok := key.(types.String)
	if !ok {
		return types.NoSuchOverloadErr()
	}
	return types.NewUnknown(1, types.NewAttributeTrail("signals."+string(name)))
}
