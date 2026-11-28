// Package money does financial arithmetic in integer minor units. It hides the
// currency exponent and the rounding rules. Operations are checked and return
// an error on overflow.
//
// WARNING: Do not use floating point values for money.
package money
