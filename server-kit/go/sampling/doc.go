// Package sampling estimates an integral over the unit cube on many nodes. It hides the
// low-discrepancy point set, the random shifts that make its error measurable, and the
// split of work between nodes. A node needs only a Plan and a Block: it exchanges no
// state with other nodes, and a repeated block gives the same bits.
package sampling
