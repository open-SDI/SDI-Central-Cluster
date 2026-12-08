package v1alpha1

import "testing"

func TestValidatePriorityBuckets_TouchingBoundaries(t *testing.T) {
	p := &MalePolicy{Spec: MalePolicySpec{PriorityBuckets: []PriorityBucket{
		{Name: "male-critical", Min: 0.8, Max: 1.0},
		{Name: "male-high", Min: 0.5, Max: 0.8},
		{Name: "male-medium", Min: 0.2, Max: 0.5},
		{Name: "male-low", Min: 0.0, Max: 0.2},
	}}}
	if err := p.ValidatePriorityBuckets(); err != nil {
		t.Fatalf("touching boundaries must be valid, got: %v", err)
	}
}

func TestValidatePriorityBuckets_Overlap(t *testing.T) {
	p := &MalePolicy{Spec: MalePolicySpec{PriorityBuckets: []PriorityBucket{
		{Name: "a", Min: 0.0, Max: 0.4},
		{Name: "b", Min: 0.3, Max: 0.6},
	}}}
	if err := p.ValidatePriorityBuckets(); err == nil {
		t.Fatal("overlapping buckets must be rejected")
	}
}

func TestValidatePriorityBuckets_Gaps(t *testing.T) {
	cases := map[string][]PriorityBucket{
		"middle gap": {{Name: "hi", Min: 0.6, Max: 1.0}, {Name: "lo", Min: 0.0, Max: 0.5}},
		"low end":    {{Name: "hi", Min: 0.6, Max: 1.0}, {Name: "mid", Min: 0.1, Max: 0.6}},
		"high end":   {{Name: "mid", Min: 0.4, Max: 0.9}, {Name: "lo", Min: 0.0, Max: 0.4}},
	}
	for name, b := range cases {
		p := &MalePolicy{Spec: MalePolicySpec{PriorityBuckets: b}}
		if err := p.ValidatePriorityBuckets(); err == nil {
			t.Errorf("%s: gap must be rejected", name)
		}
	}
	// v0.2 11.4 ③ 꼴: 0.5999 ~ 0.6 사이 0.0001 은 빈칸 아님
	v02 := &MalePolicy{Spec: MalePolicySpec{PriorityBuckets: []PriorityBucket{
		{Name: "hc", Min: 0.6, Max: 1.0}, {Name: "mc", Min: 0.4, Max: 0.5999}, {Name: "lc", Min: 0.0, Max: 0.3999},
	}}}
	if err := v02.ValidatePriorityBuckets(); err != nil {
		t.Fatalf("v0.2 buckets must be valid: %v", err)
	}
}
