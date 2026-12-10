# Changelog

Notable changes of the OpenVidu fork of `ingress`, which is versioned in lockstep with OpenVidu.
The changes of the upstream project are listed in its GitHub releases.

## [Unreleased]

### Fixed

- An ingress no longer publishes its audio and video tracks and then sends no media at all. When its audio and video
  outputs started at about the same time, the media pipeline could stop for good before the first video frame. It was
  seen with SRT pulls of MPEG-4 video and Opus audio.
- An ingress that pulls H.264 video in an MPEG-TS (SRT, UDP or HTTP) no longer fails now and then, as it starts, with
  `Your GStreamer installation is missing a plug-in`. GStreamer could look for the video decoder before it knew the
  parsed format of the stream. It was seen with SRT pulls of H.264 video and no audio.
