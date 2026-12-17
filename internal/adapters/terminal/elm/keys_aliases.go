package elm

// The key vocabulary lives in internal/adapters/terminal/keys, so the model and
// its bindings can name a key without importing the loop. These aliases are the
// names this package's parser has always used for it — a type alias adds no
// name, it carries the one that was there.

import "github.com/alayacore/alayacore/internal/adapters/terminal/keys"

type (
	Key    = keys.Key
	KeyMod = keys.KeyMod
	Chord  = keys.Chord
)

const (
	ModShift      = keys.ModShift
	ModAlt        = keys.ModAlt
	ModCtrl       = keys.ModCtrl
	ModMeta       = keys.ModMeta
	ModHyper      = keys.ModHyper
	ModSuper      = keys.ModSuper
	ModCapsLock   = keys.ModCapsLock
	ModNumLock    = keys.ModNumLock
	ModScrollLock = keys.ModScrollLock
	KeyExtended   = keys.KeyExtended

	KeyUp        = keys.KeyUp
	KeyDown      = keys.KeyDown
	KeyRight     = keys.KeyRight
	KeyLeft      = keys.KeyLeft
	KeyInsert    = keys.KeyInsert
	KeyDelete    = keys.KeyDelete
	KeyPgUp      = keys.KeyPgUp
	KeyPgDown    = keys.KeyPgDown
	KeyHome      = keys.KeyHome
	KeyEnd       = keys.KeyEnd
	KeyF1        = keys.KeyF1
	KeyF2        = keys.KeyF2
	KeyF3        = keys.KeyF3
	KeyF4        = keys.KeyF4
	KeyF5        = keys.KeyF5
	KeyF6        = keys.KeyF6
	KeyF7        = keys.KeyF7
	KeyF8        = keys.KeyF8
	KeyF9        = keys.KeyF9
	KeyF10       = keys.KeyF10
	KeyF11       = keys.KeyF11
	KeyF12       = keys.KeyF12
	KeyBackspace = keys.KeyBackspace
	KeyTab       = keys.KeyTab
	KeyEnter     = keys.KeyEnter
	KeyEscape    = keys.KeyEscape
	KeySpace     = keys.KeySpace
)
