package cli

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// CPU quantities are stored in thousandths of a CPU to avoid floating-point
// rounding in capacity accounting.
type cpuQuantity int64

func (quantity *cpuQuantity) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode || (node.Tag != "!!str" && node.Tag != "!!int" && node.Tag != "!!float") {
		return errors.New("CPU must be a positive number with at most three decimal places")
	}
	value, ok := new(big.Rat).SetString(node.Value)
	if !ok {
		return errors.New("CPU must be a positive number with at most three decimal places")
	}
	value.Mul(value, big.NewRat(1000, 1))
	if !value.IsInt() || !value.Num().IsInt64() || value.Sign() <= 0 {
		return errors.New("CPU must be a positive number with at most three decimal places")
	}
	*quantity = cpuQuantity(value.Num().Int64())
	return nil
}

type memoryQuantity int64

func (quantity *memoryQuantity) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode || (node.Tag != "!!str" && node.Tag != "!!int") {
		return errors.New("memory must be a positive number of bytes or use KiB, MiB, GiB or TiB")
	}
	value := node.Value
	multiplier := int64(1)
	for _, unit := range []struct {
		suffix string
		size   int64
	}{{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40}, {"B", 1}} {
		if strings.HasSuffix(value, unit.suffix) {
			value = strings.TrimSuffix(value, unit.suffix)
			multiplier = unit.size
			break
		}
	}
	if value == "" || strings.Trim(value, "0123456789") != "" {
		return errors.New("memory must be a positive number of bytes or use KiB, MiB, GiB or TiB")
	}
	number, err := strconv.ParseInt(value, 10, 64)
	if err != nil || number <= 0 || number > math.MaxInt64/multiplier {
		return fmt.Errorf("memory quantity %q is out of range", node.Value)
	}
	*quantity = memoryQuantity(number * multiplier)
	return nil
}
