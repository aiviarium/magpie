package interfaces

import "testing"

func TestDefinitions(t *testing.T) {
	for _, d := range append(All(), Internal()...) {
		if err := d.Err(); err != nil {
			t.Errorf("%s: %v", d.ID(), err)
			continue
		}
		i := d.Interface()
		n := 0
		for _, s := range i.Services {
			n += len(s.Methods)
		}
		t.Logf("%s: %d types, %d methods, %d sigils", d.ID(), len(i.Types), n, len(i.Sigils))
	}
}
