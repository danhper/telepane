package fleet

// Limits on what a peer may make this host store. The publisher already keeps
// each mirrored file under maxMirrorFile; a subscriber cannot rely on the peer
// being the telepane it expects, so it enforces the same rule and bounds the
// totals.
//
// They are variables so that tests can shrink them.
var (
	// maxChannelFiles is the most files kept per host and channel.
	maxChannelFiles = 2048
	// maxChannelBytes is the most file data kept per host and channel.
	maxChannelBytes = 64 << 20
	// maxHostChannels is the most channels kept per host.
	maxHostChannels = 64
)

// mirrorBudget tracks what one session has stored for one host. Not safe for
// concurrent use; the subscriber's read loop owns it.
type mirrorBudget struct {
	files    map[string]int // "channel/path" -> size
	channels map[string]*channelUse
}

type channelUse struct{ files, bytes int }

func newMirrorBudget() *mirrorBudget {
	return &mirrorBudget{files: map[string]int{}, channels: map[string]*channelUse{}}
}

// admit records a file of size bytes if it fits, replacing an earlier copy of
// the same file. When it does not fit it records nothing and says why.
func (b *mirrorBudget) admit(channel, path string, size int) (ok bool, why string) {
	if size > maxMirrorFile {
		return false, "file is larger than the per-file limit"
	}
	key := channel + "/" + path
	old, had := b.files[key]
	use := b.channels[channel]
	if use == nil {
		if len(b.channels) >= maxHostChannels {
			return false, "too many channels"
		}
		use = &channelUse{}
	}
	files, bytes := use.files, use.bytes
	if had {
		files--
		bytes -= old
	}
	if files+1 > maxChannelFiles {
		return false, "too many files in the channel"
	}
	if bytes+size > maxChannelBytes {
		return false, "channel is over its size limit"
	}
	use.files, use.bytes = files+1, bytes+size
	b.channels[channel] = use
	b.files[key] = size
	return true, ""
}

// forget drops a file from the totals.
func (b *mirrorBudget) forget(channel, path string) {
	key := channel + "/" + path
	size, had := b.files[key]
	if !had {
		return
	}
	delete(b.files, key)
	if use := b.channels[channel]; use != nil {
		use.files--
		use.bytes -= size
		if use.files <= 0 {
			delete(b.channels, channel)
		}
	}
}
