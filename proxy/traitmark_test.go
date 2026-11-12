package proxy

import (
	"testing"
)

func TestProbeModelIdentity(t *testing.T) {
	// Case 1: Genuine match
	match1, _ := ProbeModelIdentity("I am Qwen, developed by Alibaba Cloud.", "qwen3.8-max")
	if !match1 {
		t.Fatalf("expected identity match for Qwen")
	}

	// Case 2: Mismatch (asked for Qwen, answered GLM)
	match2, note2 := ProbeModelIdentity("Xin chào, tôi là GLM do Z.ai phát triển.", "qwen3.8-max")
	if match2 {
		t.Fatalf("expected mismatch when model declares GLM for Qwen")
	}
	if note2 == "" {
		t.Fatalf("expected detailed mismatch note")
	}
}

func TestVerifyConstraintMath(t *testing.T) {
	// a%7==0, b%11==0, c%13==0, d>20, a+b+c+d=100
	// e.g.: a=14, b=22, c=26, d=38 -> sum = 100, 14%7=0, 22%11=0, 26%13=0, 38>20
	validSolution := "The solution is: a=14, b=22, c=26, d=38."
	passed, note := VerifyConstraintMath(validSolution)
	if !passed {
		t.Fatalf("expected valid solution to pass, got: %s", note)
	}

	// Invalid sum: a=7, b=11, c=13, d=21 -> sum = 52 != 100
	invalidSum := "Here are the numbers: a=7, b=11, c=13, d=21."
	passedInv, _ := VerifyConstraintMath(invalidSum)
	if passedInv {
		t.Fatalf("expected invalid sum to fail")
	}

	// Missing variable
	missingVar := "a=14, b=22, c=26"
	passedMiss, _ := VerifyConstraintMath(missingVar)
	if passedMiss {
		t.Fatalf("expected missing variable to fail")
	}
}

func TestVerifySVGStructure(t *testing.T) {
	validSVG := `<svg viewBox="0 0 100 100" xmlns="http://www.w3.org/2000/svg"><circle cx="50" cy="50" r="30" fill="red"/></svg>`
	passed, note := VerifySVGStructure(validSVG)
	if !passed {
		t.Fatalf("expected valid SVG to pass, got: %s", note)
	}

	invalidSVG := `<div>Not an svg</div>`
	passedInv, _ := VerifySVGStructure(invalidSVG)
	if passedInv {
		t.Fatalf("expected non-SVG to fail")
	}
}
