package runtime

import "testing"

func TestOwnership(t *testing.T) {
	l := OwnerLabels("r", "default", "deployment/web", "0123456789abcdef")
	if err := ValidateLabels(l); err != nil {
		t.Fatal(err)
	}
	if !Owned(l, "r") || !Owned(l, "") || Owned(l, "other") {
		t.Error("Owned release matching")
	}
	for _, k := range RequiredLabels {
		m := MergeLabels(l)
		delete(m, k)
		if ValidateLabels(m) == nil || Owned(m, "") {
			t.Errorf("missing %s accepted", k)
		}
	}
	m := MergeLabels(l, map[string]string{LabelManaged: "yes"})
	if ValidateLabels(m) == nil {
		t.Error("managed=yes accepted")
	}
	if Owned(nil, "") {
		t.Error("nil labels owned")
	}
}
