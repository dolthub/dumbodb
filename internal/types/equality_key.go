// Copyright 2026 Dolthub, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package types

import (
	"encoding/binary"
	"math"
	"math/big"
	"strconv"
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"
)

// AppendEqualityKey appends to dst a key two values share exactly when Compare
// finds them equal, taking an array as a whole. stringKey, when not nil,
// returns the key strings compare by.
func AppendEqualityKey(dst []byte, v any, stringKey func(string) []byte) []byte {
	if s, ok := StringOrSymbol(v); ok {
		dst = append(dst, 's')
		if stringKey != nil {
			return appendSized(dst, stringKey(s))
		}
		return append(binary.AppendUvarint(dst, uint64(len(s))), s...)
	}
	switch v := v.(type) {
	case *Document:
		dst = binary.AppendUvarint(append(dst, 'd'), uint64(v.Len()))
		for i := range v.Len() {
			name, value := v.FieldAt(i)
			dst = append(binary.AppendUvarint(dst, uint64(len(name))), name...)
			dst = AppendEqualityKey(dst, value, stringKey)
		}
		return dst
	case *Array:
		dst = binary.AppendUvarint(append(dst, 'a'), uint64(v.Len()))
		for _, value := range v.s {
			dst = AppendEqualityKey(dst, value, stringKey)
		}
		return dst
	case int32:
		return appendIntKey(dst, int64(v))
	case int64:
		return appendIntKey(dst, v)
	case float64:
		return appendFloatKey(dst, v)
	case Decimal128:
		return appendDecimalKey(dst, v)
	case bool:
		if v {
			return append(dst, 't')
		}
		return append(dst, 'f')
	case NullType:
		return append(dst, 'n')
	case UndefinedType:
		return append(dst, 'u')
	case MinKeyType:
		return append(dst, '-')
	case MaxKeyType:
		return append(dst, '+')
	case ObjectID:
		return append(append(dst, 'o'), v[:]...)
	case time.Time:
		return binary.BigEndian.AppendUint64(append(dst, 'm'), uint64(v.UnixMilli()))
	case Timestamp:
		return binary.BigEndian.AppendUint64(append(dst, 'T'), uint64(v))
	case Binary:
		return appendSized(append(dst, 'b', byte(v.Subtype)), v.B)
	case JavaScript:
		return appendSized(append(dst, 'j'), []byte(v))
	case Regex:
		return appendSized(append(dst, 'r'), []byte(v.Pattern+"\x00"+v.Options))
	}
	panic("AppendEqualityKey: unexpected type")
}

func appendSized(dst, b []byte) []byte {
	return append(binary.AppendUvarint(dst, uint64(len(b))), b...)
}

func appendIntKey(dst []byte, v int64) []byte {
	return binary.BigEndian.AppendUint64(append(dst, 'i'), uint64(v))
}

func appendFloatKey(dst []byte, v float64) []byte {
	switch {
	case math.IsNaN(v):
		return append(dst, 'N')
	case v == math.Trunc(v) && v >= -(1<<63) && v < 1<<63:
		return appendIntKey(dst, int64(v))
	}
	return binary.BigEndian.AppendUint64(append(dst, 'F'), math.Float64bits(v))
}

// appendDecimalKey keys a decimal by the integer or float64 it equals, or else
// by its digits.
func appendDecimalKey(dst []byte, v Decimal128) []byte {
	coeff, exp, err := primitive.NewDecimal128(v.H, v.L).BigInt()
	if err != nil {
		class, _, _ := numericParts(v)
		switch class {
		case numNegInf:
			return appendFloatKey(dst, math.Inf(-1))
		case numPosInf:
			return appendFloatKey(dst, math.Inf(1))
		}
		return append(dst, 'N')
	}
	if coeff.Sign() == 0 {
		return appendIntKey(dst, 0)
	}
	ten, rem := big.NewInt(10), new(big.Int)
	for {
		q, r := new(big.Int).QuoRem(coeff, ten, rem)
		if r.Sign() != 0 {
			break
		}
		coeff, exp = q, exp+1
	}
	if exp >= 0 && exp <= 19 {
		if n := new(big.Int).Mul(coeff, pow10big(exp)); n.IsInt64() {
			return appendIntKey(dst, n.Int64())
		}
	}
	digits := coeff.String() + "E" + strconv.Itoa(exp)
	if f, err := strconv.ParseFloat(digits, 64); err == nil && f != 0 {
		if _, r, ok := numericParts(v); ok && r.Cmp(new(big.Rat).SetFloat64(f)) == 0 {
			return appendFloatKey(dst, f)
		}
	}
	return appendSized(append(dst, 'D'), []byte(digits))
}
