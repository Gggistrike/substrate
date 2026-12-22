# Input is the raw, single-layer result of erofs-convert.
def pinned: test("^[^ @/]+/[^ @]+@sha256:[0-9a-f]{64}$");
if (($source|pinned) and ($atelet|pinned)
    and (.annotations["io.anycache/source-image"] == $source)
    and (.annotations["io.anycache/source-manifest-digest"] == ($source | split("@")[1]))
    and (.annotations["io.anycache/source-platform"] == "linux/amd64")
    and ($repo | test("^[a-z0-9.-]+(:[0-9]+)?/[a-z0-9._/-]+$"))
    and (.layers | length == 1)
    and (.layers[0].mediaType == "application/vnd.oci.image.layer.v1+erofs")
    and (.layers[0].digest | test("^sha256:[0-9a-f]{64}$")))
then
  .layers[0].digest as $blob |
  {spec:{template:{spec:{
    containers:[{
      name:"atelet", image:$atelet,
      env:[{name:"ATE_EROX_SOURCE",value:$source},
           {name:"ATE_EROX_BLOB",value:($repo+"@"+$blob)}],
      volumeMounts:[{name:"erox-ate-socket", mountPath:"/run/erox-ate",readOnly:true}]
    }],
    volumes:[{name:"erox-ate-socket",hostPath:{path:"/run/erox-ate",type:"Directory"}}]
  }}}}
else error("expected pinned source and atelet, a bare target repo and matching linux/amd64 erofs-convert manifest")
end
