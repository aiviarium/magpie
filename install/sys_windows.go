package install

import "os"

func owner(os.FileInfo) [2]int { return [2]int{-1, -1} }
