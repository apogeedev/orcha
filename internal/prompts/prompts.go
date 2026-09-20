package prompts

import _ "embed"

//go:generate sh -c "mkdir -p embedded && cp ../../prompts/director.md embedded/director.md"
//go:generate sh -c "mkdir -p embedded && cp ../../prompts/local_director_title.md embedded/local_director_title.md"
//go:generate sh -c "mkdir -p embedded && cp ../../prompts/bug_report.md embedded/bug_report.md"

//go:embed embedded/director.md
var Director string

//go:embed embedded/local_director_title.md
var DirectorTitle string

//go:embed embedded/bug_report.md
var BugReport string
