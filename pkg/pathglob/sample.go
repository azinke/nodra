package pathglob

import (
	"path"
	"regexp/syntax"
	"strings"

	"github.com/azinke/nodra/pkg/fsroot"
)

// Sample returns one relative file path matched by this pattern, if one can
// be produced without using a filesystem. It is intended for simulation.
func (glob Pattern) Sample() (string, bool) {
	for _, alternative := range glob.alternatives {
		parts := make([]string, 0, len(alternative))
		for _, component := range alternative {
			if component.deep {
				parts = append(parts, "simulated")
				continue
			}
			expression, err := syntax.Parse(component.re.String(), syntax.Perl)
			if err != nil {
				break
			}
			parts = append(parts, sampleExpression(expression))
		}
		if len(parts) != len(alternative) {
			continue
		}
		candidate := path.Clean(strings.Join(parts, "/"))
		if !fsroot.ValidName(candidate) {
			continue
		}
		if match, err := glob.Match(candidate, &Budget{}); err == nil && match {
			return candidate, true
		}
	}
	return "", false
}

func sampleExpression(expression *syntax.Regexp) string {
	switch expression.Op {
	case syntax.OpLiteral:
		return string(expression.Rune)
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return "x"
	case syntax.OpCharClass:
		for index := 0; index < len(expression.Rune); index += 2 {
			for _, candidate := range []rune{'x', 'a', '0', '-', '_', 'z'} {
				if candidate >= expression.Rune[index] && candidate <= expression.Rune[index+1] {
					return string(candidate)
				}
			}
		}
		for index := 0; index < len(expression.Rune); index += 2 {
			candidate := max(expression.Rune[index], 33)
			if candidate <= expression.Rune[index+1] {
				return string(candidate)
			}
		}
	case syntax.OpConcat:
		var result strings.Builder
		for _, part := range expression.Sub {
			result.WriteString(sampleExpression(part))
		}
		return result.String()
	case syntax.OpAlternate, syntax.OpCapture, syntax.OpStar, syntax.OpPlus, syntax.OpQuest:
		return sampleExpression(expression.Sub[0])
	case syntax.OpRepeat:
		return strings.Repeat(sampleExpression(expression.Sub[0]), expression.Min)
	}
	return ""
}
