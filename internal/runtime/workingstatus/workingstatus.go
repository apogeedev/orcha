package workingstatus

// Status is the working indicator for a tmux pane.
type Status struct {
	Working        bool
	ElapsedSeconds int
	Label          string
}
