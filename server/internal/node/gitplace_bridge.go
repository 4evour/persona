package node

import (
	"github.com/nwverse/persona/server/internal/node/gitplace"
	"github.com/nwverse/persona/server/internal/proto"
)

type gitPlace = gitplace.Place
type gitPlaceCache = gitplace.Cache

const gitPlaceReaders = gitplace.Readers

func newGitPlaceCache(read func(string) gitPlace) *gitPlaceCache { return gitplace.NewCache(read) }
func readGitPlace(cwd string) gitPlace                           { return gitplace.Read(cwd) }
func physicalGitPlace(cwd string) gitPlace                       { return gitplace.Physical(cwd) }
func fillGitPlace(s *proto.Session)                              { gitplace.Fill(s) }
func fillGitPlaceFrom(s *proto.Session, get func(*gitPlaceCache, string) gitPlace) {
	gitplace.FillFrom(s, get)
}
func fillCurrentGitPlace(s *proto.Session, currentCwd string) { gitplace.FillCurrent(s, currentCwd) }
func samePhysicalDir(a, b string) bool                        { return gitplace.SamePhysicalDir(a, b) }

var (
	gitPlaces    = gitplace.Places
	physicalDirs = gitplace.Dirs
)

func swapGitPlaceGlobals(gp, pd *gitPlaceCache) func() {
	oldG, oldP := gitplace.Places, gitplace.Dirs
	gitplace.Places, gitplace.Dirs = gp, pd
	gitPlaces, physicalDirs = gp, pd
	return func() {
		gitplace.Places, gitplace.Dirs = oldG, oldP
		gitPlaces, physicalDirs = oldG, oldP
	}
}

func pointedGitDir(file, dir string) string { return gitplace.PointedGitDir(file, dir) }
func commonDir(gitDir string) string        { return gitplace.CommonDir(gitDir) }
