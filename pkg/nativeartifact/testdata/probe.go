package main

var value = 3

func leaf(input int) int { return input + 11 }

//go:noinline
func probe(input int) int { return leaf(input) }

func main() { println(probe(value)) }
