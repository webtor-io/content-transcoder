package services

// inputFormats are the demuxers FFmpeg may open a source with
// (-format_whitelist): containers, elementary streams and single images,
// which hold their media themselves. Left out are the formats that name
// other files or addresses for FFmpeg to open (hls, concat, dash, imf, sdp,
// rtsp, image2, vobsub, mlv): a source is user content and must not choose
// what this service requests. -protocol_whitelist does not cover that, the
// addresses are http like the source itself.
//
// srt and ass are here for AVI: its embedded subtitles are opened by a
// demuxer of their own under the same list (libavformat/avidec.c,
// read_gab2_sub). Keep the list the same as in content-prober.
const inputFormats = "matroska,webm,mov,mp4,m4a,3gp,3g2,mj2,avi,mpegts,mpeg,mpegvideo,m4v," +
	"h264,hevc,vc1,av1,obu,ivf,flv,asf,asf_o,rm,mxf,nut,wtv,dv,gxf,nsv,nuv," +
	"ogg,mp3,aac,ac3,eac3,ac4,dts,dtshd,truehd,mlp,flac,wav,w64,aiff,au,caf,amr," +
	"ape,wv,tta,tak,mpc,mpc8,shn,dsf,iff,oma," +
	"jpeg_pipe,png_pipe,webp_pipe,gif,bmp_pipe,tiff_pipe," +
	"srt,ass"
