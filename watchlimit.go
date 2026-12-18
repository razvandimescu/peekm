package main

func entryLimit(descriptors, vnodes uint64) int {
	return int(min(descriptors/4*3, vnodes/8))
}
