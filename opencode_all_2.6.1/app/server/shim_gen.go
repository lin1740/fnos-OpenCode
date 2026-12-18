package main

import "sync/atomic"

// 浏览器补丁：把"不理解 /app/opencode 前缀"的 Web 应用适配到飞牛门户路径下。
// 覆盖 fetch / XHR / WebSocket / Worker / EventSource 的路径改写。
// 注意：本常量必须是**语法正确**的 JS（用 node --check 校验过），否则整个补丁不会执行。

const RUNTIME_SHIM = `(function(){
  try{
    // 旧版 WebView 兼容：2.2.6 前端使用了 2023 年后才普及的 JS API，鸿蒙 ArkWeb /
    // iOS WKWebView / 安卓 System WebView 多数不提供。缺失时 health 探测与列表渲染
    // 会直接抛 TypeError，前端回退成「Can't reach this server」。只在缺失时补，
    // 新浏览器全程 no-op。这段必须早于所有应用脚本，且本身只用 ES5 语法。
    (function(){
      function def(o,k,v){
        try{
          if(o && typeof o[k]==="undefined")
            Object.defineProperty(o,k,{value:v,writable:true,configurable:true});
        }catch(e){ try{ if(o && !o[k]) o[k]=v; }catch(e2){} }
      }
      def(Promise,"try",function(fn){
        var a=Array.prototype.slice.call(arguments,1), self=this;
        return new Promise(function(res,rej){
          var v; try{ v=fn.apply(self,a); }catch(e){ rej(e); return; } res(v);
        });
      });
      def(Promise,"withResolvers",function(){
        var res,rej,p=new Promise(function(a,b){res=a;rej=b;});
        return {promise:p,resolve:res,reject:rej};
      });
      def(Map,"groupBy",function(items,fn){
        var out=new Map(), arr=Array.prototype.slice.call(items), i,k;
        for(i=0;i<arr.length;i++){ k=fn(arr[i],i); if(!out.has(k))out.set(k,[]); out.get(k).push(arr[i]); }
        return out;
      });
      def(Object,"groupBy",function(items,fn){
        var out=Object.create(null), arr=Array.prototype.slice.call(items), i,k;
        for(i=0;i<arr.length;i++){ k=fn(arr[i],i); if(!out[k])out[k]=[]; out[k].push(arr[i]); }
        return out;
      });
      def(Object,"hasOwn",function(o,k){ return Object.prototype.hasOwnProperty.call(o,k); });
      def(URL,"canParse",function(u,b){ try{ new URL(u,b); return true; }catch(e){ return false; } });
      def(Array.prototype,"toSorted",function(cmp){ return this.slice().sort(cmp); });
      def(Array.prototype,"toReversed",function(){ return this.slice().reverse(); });
      def(Array.prototype,"toSpliced",function(){
        var a=this.slice(), args=Array.prototype.slice.call(arguments);
        Array.prototype.splice.apply(a,args); return a;
      });
      def(Array.prototype,"with",function(i,v){
        var a=this.slice(), k=i<0?this.length+i:i;
        if(k<0||k>=this.length)throw new RangeError("Invalid index");
        a[k]=v; return a;
      });
      if(typeof AbortSignal!=="undefined" && typeof AbortController!=="undefined"){
        def(AbortSignal,"timeout",function(ms){
          var c=new AbortController();
          setTimeout(function(){ try{ c.abort(new DOMException("Timeout","TimeoutError")); }catch(e){ c.abort(); } },ms);
          return c.signal;
        });
      }
    })();

    var PB="/app/opencode";
    // 诊断信标：手机端白屏时把现场（脚本错误 / 首屏渲染状态）回传给网关写日志。
    // 只在出错或 7 秒后各发一次，正常使用只多一个极小请求，不影响功能与安全。
    (function(){
      var sent=0;
      function rep(kind,msg){
        try{
          if(sent>8)return; sent++;
          var u=PB+"/gateway/jserr?k="+encodeURIComponent(kind)+"&m="+encodeURIComponent(String(msg||"").slice(0,400));
          if(navigator.sendBeacon){ navigator.sendBeacon(u,""); }
          else{ var x=new XMLHttpRequest(); x.open("POST",u,true); x.send(""); }
        }catch(e){}
      }
      try{
        window.addEventListener("error",function(e){
          var m=(e&&e.message||"err")+" @"+(e&&e.filename||"")+":"+(e&&e.lineno||0);
          if(e&&e.error&&e.error.stack)m+=" "+String(e.error.stack).slice(0,300);
          rep("error",m);
        });
        window.addEventListener("unhandledrejection",function(e){
          var r=e&&e.reason; rep("reject",(r&&(r.stack||r.message))||String(r));
        });
        // 应用内部错误边界会吞掉异常，只在 console 里留痕 —— 这里转发到网关日志
        try{
          var _ce=console.error,_cw=console.warn;
          console.error=function(){
            try{ rep("console",Array.prototype.map.call(arguments,function(x){
              return (x&&(x.stack||x.message))||String(x);}).join(" ").slice(0,380)); }catch(e){}
            return _ce.apply(console,arguments);
          };
          console.warn=function(){
            try{ rep("warn",Array.prototype.map.call(arguments,function(x){return String(x);}).join(" ").slice(0,260)); }catch(e){}
            return _cw.apply(console,arguments);
          };
        }catch(e){}
      }catch(e){}
    })();
    var P0=location.pathname;
    // 门户环境判定：地址栏带前缀，或服务端注入的 <base href> 指向门户前缀。
    // 手机 APP 经外网中转时地址栏可能被改写成 "/"，只看 location.pathname 会误判为
    // 直连入口，整段补丁不生效，前端按 location.origin 拼出的 /api/* 就到不了应用。
    var _bh="";
    try{
      var _bs=document.getElementsByTagName("base");
      if(_bs&&_bs[0]&&_bs[0].getAttribute)_bh=_bs[0].getAttribute("href")||"";
    }catch(e){}
    if(P0.indexOf(PB)!==0 && _bh.indexOf(PB)<0)return;
    // SPA 路由按 location.pathname 匹配根路由，这里在应用脚本运行前把地址伪装成 "/"
    // （真实请求路径仍由下方 fetch/XHR 补丁补回前缀，<base href> 保证相对路径正确）
    try{
      var _rune=!document.querySelector('meta[name="x-gw-rune"]'); // true = 非 Rune（2.5.x 及更早）
      if(_rune) history.replaceState(null,"","/");
      else if(window.__gwApi)window.__gwApi.rune=1;
    }catch(e){}
    // Rune 前端启动时先尝试 WebAssembly.compileStreaming 编译 27MB 主 wasm。
    // 部分 WebView / 代理组合下流式编译会在下载完成后才失败，boot.js 随即把整个 wasm
    // 重新下载一遍再编译（手机外网中转下等于多等一倍时间）。这里换成 API 等价的
    // 「读取字节再编译」实现：同一份 Response 只下载一次，任何浏览器都走这条路。
    try{
      if(document.querySelector('meta[name="x-gw-rune"]') && typeof WebAssembly==="object" && typeof WebAssembly.compileStreaming==="function"){
        var _cs=function(src){
          return Promise.resolve(src).then(function(r){
            if(!r||typeof r.arrayBuffer!=="function")throw new TypeError("compileStreaming: invalid response");
            return r.arrayBuffer();
          }).then(function(b){ return WebAssembly.compile(b); });
        };
        try{ Object.defineProperty(WebAssembly,"compileStreaming",{value:_cs,writable:true,configurable:true}); }
        catch(e1){ try{ WebAssembly.compileStreaming=_cs; }catch(e2){} }
      }
    }catch(e){}
    // 关闭 wasm 预热 worker：boot.js 在 hasJspi && userAgentData && deviceMemory>=4 && cores>=4 时
    // 会另起最多 3 个 worker，各自再下载一份 27MB wasm 编译；手机/外网中转下只会更慢。
    try{
      Object.defineProperty(navigator,"deviceMemory",{get:function(){return 2;},configurable:true});
    }catch(e5){ try{ navigator.deviceMemory=2; }catch(e6){} }
    // 2.6.0 Rune/WASM 客户端：读地址栏 #token= / ?auth_token= 完成配对。
    // 刚才 replaceState 会把原参数清掉，这里把网关预取的令牌补回 hash，前端启动时消费。
    try{
      var _tk="";
      try{
        var _m=document.querySelector('meta[name="x-gw-token"]');
        if(_m)_tk=_m.getAttribute("content")||"";
      }catch(e){}
      if(!_tk)_tk=window.__GW_TOKEN||"";
      if(_tk && location.hash.indexOf("token=")<0){
        location.hash="token="+encodeURIComponent(_tk);
        if(window.__gwApi)window.__gwApi.paired=1;
      }
    }catch(e){}
    // 2.6.0 Rune：WASM 启动时用 window.opencodeStarted 里已落定的 /api/info（auth 匹配、2xx）
    // 判定"服务器已确认"（has_verified_info → REACHED），否则认为没连上、停在「连接到服务器」。
    // boot.js 只预取 /api/project、/api/session…、/api/session/active，没有 /api/info，
    // 这里补一条同结构的预取条目（等 boot 给 window.opencodeStarted 赋值时塞进去）。
    try{
      if(_tk && document.querySelector('meta[name="x-gw-rune"]')){
        (function(){
          var _base=location.origin+location.pathname.replace(/\/+$/,"");
          var _iu=_base+"/api/info";
          var _auth="Basic "+btoa("opencode:"+_tk);
          // 服务器登记：2.6.0 网页版在没有「已配置服务器」时会强制显示「连接到服务器」。
          // 注册表存在 localStorage['opencode.global.dat:server'] = {list:[{type:'http',http:{url,username,password}}]}，
          // 这里把我们这台（当前页面所在 base + 会话令牌）登记进去，应用才跳过连接界面进主界面。
          try{
            var _k="opencode.global.dat:server";
            var _v=null;
            try{ _v=JSON.parse(localStorage.getItem(_k)||"null"); }catch(e3){ _v=null; }
            if(!_v||typeof _v!=="object")_v={list:[]};
            if(!Array.isArray(_v.list))_v.list=[];
            var _hit=false;
            for(var _i=0;_i<_v.list.length;_i++){
              var _it=_v.list[_i];
              if(_it&&_it.http&&typeof _it.http.url==="string"&&_it.http.url.replace(/\/+$/,"")===_base){
                _it.http.username="opencode"; _it.http.password=_tk; _hit=true;
              }
            }
            if(!_hit)_v.list.push({type:"http",http:{url:_base,username:"opencode",password:_tk}});
            localStorage.setItem(_k,JSON.stringify(_v));
          }catch(e3){}
          var _ctrl=new AbortController();
          var _e={auth:_auth,controller:_ctrl,promise:null,done:undefined};
          _e.promise=fetch(_iu,{headers:{Authorization:_auth},credentials:"omit",cache:"no-store",redirect:"manual",signal:_ctrl.signal}).then(function(r){
            return r.arrayBuffer().then(function(ab){
              _e.done={status:r.status,headers:Array.prototype.slice.call(r.headers),body:new Uint8Array(ab),type:r.type||"default",redirected:!!r.redirected,exceeded:false,limit:64<<20,length:ab.byteLength};
              return _e.done;
            });
          });
          _e.promise.catch(function(){});
          var _os=undefined;
          try{
            Object.defineProperty(window,"opencodeStarted",{configurable:true,
              set:function(m){ _os=m; try{ if(m&&m.set){ m.set(_iu,_e); _e.promise.then(function(){ try{ m.set(_iu,_e); }catch(e2){} },function(){}); } }catch(e2){} },
              get:function(){ return _os; }});
          }catch(e2){}
        })();
      }
    }catch(e){}
    function fix(u){
      try{
        if(u&&typeof u==="object"&&typeof u.href==="string"){u=u.href;}
        if(typeof u!=="string"||!u)return u;
        if(u.indexOf("//")===0)return u;
        if(u.charAt(0)==="/"){
          if(u===PB||u.indexOf(PB+"/")===0)return u;
          return PB+u;
        }
        var i=u.indexOf("://");
        if(i>0){
          var rest=u.slice(i+3), j=rest.indexOf("/");
          var host=j<0?rest:rest.slice(0,j);
          if(host!==location.host)return u;
          var pp=j<0?"/":rest.slice(j);
          if(pp===PB||pp.indexOf(PB+"/")===0)return u;
          return u.slice(0,i+3)+host+PB+pp;
        }
        return u;
      }catch(e){return u;}
    }
    window.__gwFix=fix;
    // 首屏资源并行预取：主 wasm 下载/编译期间，先把随后必用的插件包、分块 wasm、拼写词库
    // 并行取回内存；前端真正请求时直接命中，省去外网中转下逐个串行的 RTT。
    var _pre={}, _nf=window.fetch;
    var _PFX=[
      "plugins/btw.psbcpack","plugins/context.psbcpack","plugins/details.psbcpack",
      "plugins/file.psbcpack","plugins/goal.psbcpack","plugins/media.psbcpack",
      "plugins/review.psbcpack","plugins/rune-ui.psbcpack","plugins/sources.psbcpack",
      "plugins/terminal.psbcpack","plugins/usage.psbcpack","plugins/debug.psbcpack",
      "psychoscript.9a78a097a871.wasm","shared.17125aa7a5a7.wasm",
      "spell/en-US.aff","spell/en-US.dic","spell.wasm"
    ];
    function _preKey(u){
      try{ return new URL(u,location.href).pathname; }catch(e){ return String(u||"").split("?")[0]; }
    }
    function _prefetch(){
      try{
        for(var i=0;i<_PFX.length;i++){
          (function(p){
            var u=PB+"/"+p;
            try{
              _nf.call(window,u,{credentials:"include"}).then(function(r){
                if(!r||!r.ok)return;
                var ct=(r.headers&&r.headers.get("content-type"))||"";
                if(ct.indexOf("text/html")>=0)return;
                return r.arrayBuffer().then(function(b){ _pre[_preKey(u)]={buf:b,ct:ct}; });
              }).catch(function(){});
            }catch(e){}
          })(_PFX[i]);
        }
      }catch(e){}
    }
    setTimeout(_prefetch,600);
    // 事件流合并：HTTP/1.1 下浏览器对同一来源只给 6 条连接，而前端打开会话后
    // 会同时建 5~6 条 /api/event，把连接池占满 —— 之后发消息的 POST 只能排队，
    // 表现就是「点了发送没反应、服务端日志里连请求都没有」。
    // 这里把同一 URL 的重复订阅合并到一条真实连接，按订阅者分流**原始字节**：
    // 不新增事件、不改事件内容、不重放丢失事件，只把一条流分给多个消费者；
    // 任何异常都退回普通 fetch，不影响功能。
    var _hubs={};
    function isEventUrl(u){ return typeof u==="string" && /\/api\/event(\?|$)/.test(u); }
    function startHub(url){
      var hub={url:url,subs:[],dead:false,head:"",enc:null};
      var ctrl=null, hbT=0, hbEmpty=0;
      try{ ctrl=new AbortController(); }catch(e){}
      // 事件流保活：40 多 MB/外网中转下小注释块可能被缓冲，前端 45 秒收不到字节就会判定断线并
      // 进入重连，期间发送的消息会卡在「等待连接」。这里每 2 秒在浏览器侧合成 SSE 注释帧，
      // 直接喂给订阅流（注释帧被标准 SSE 解析忽略，不产生任何事件、不改业务数据）。
      var HB=new Uint8Array([58,32,107,101,101,112,97,108,105,118,101,10,10]); // ": keepalive\n\n"
      function flush(){
        if(hub.dead)return;
        hub.dead=true; hbEmpty=0;
        try{ clearInterval(hbT); }catch(e){}
        for(var i=0;i<hub.subs.length;i++){ try{ hub.subs[i].ctl.close(); }catch(e){} }
        hub.subs.length=0;
        if(_hubs[url]===hub)delete _hubs[url];
      }
      hbT=setInterval(function(){
        if(hub.dead){ try{ clearInterval(hbT); }catch(e){} return; }
        if(!hub.subs.length){
          hbEmpty++;
          if(hbEmpty>=4){ try{ if(ctrl)ctrl.abort(); }catch(e){} flush(); }
          return;
        }
        hbEmpty=0;
        for(var i=0;i<hub.subs.length;i++){
          try{ hub.subs[i].ctl.enqueue(HB.slice()); }catch(e){}
        }
      },2000);
      try{
        _f.call(window,url,ctrl?{signal:ctrl.signal}:undefined).then(function(res){
          if(!res||!res.body||!res.body.getReader){ flush(); return; }
          var reader=res.body.getReader(), dec=null;
          try{ dec=new TextDecoder(); hub.enc=new TextEncoder(); }catch(e){}
          (function pump(){
            reader.read().then(function(r){
              if(r.done){ flush(); return; }
              var chunk=r.value;
              if(dec&&hub.head.length<4096){
                try{
                  hub.head+=dec.decode(chunk,{stream:true});
                  var cut=hub.head.lastIndexOf("\n\n");
                  if(cut>0)hub.head=hub.head.slice(0,cut+2);
                  if(hub.head.length>4096)hub.head=hub.head.slice(0,4096);
                }catch(e){}
              }
              for(var i=0;i<hub.subs.length;i++){
                try{ hub.subs[i].ctl.enqueue(new Uint8Array(chunk)); }catch(e){}
              }
              pump();
            }).catch(function(){ flush(); });
          })();
        }).catch(function(){ flush(); });
      }catch(e){ flush(); }
      return hub;
    }
    function sseSubscribe(url){
      try{
        if(typeof ReadableStream==="undefined"||typeof Response==="undefined")throw 0;
        var hub=_hubs[url];
        if(!hub||hub.dead){ hub=startHub(url); _hubs[url]=hub; }
        var sub={ctl:null};
        var stream=new ReadableStream({
          start:function(c){
            sub.ctl=c; hub.subs.push(sub);
            // 后加入的订阅者补发已收到的开头（只补原样的握手帧，切在完整帧边界）
            if(hub.head&&hub.enc){ try{ c.enqueue(hub.enc.encode(hub.head)); }catch(e){} }
          },
          cancel:function(){ var i=hub.subs.indexOf(sub); if(i>=0)hub.subs.splice(i,1); }
        });
        return Promise.resolve(new Response(stream,{
          status:200,
          headers:{"Content-Type":"text/event-stream","Cache-Control":"no-cache","X-Accel-Buffering":"no"}
        }));
      }catch(e){ return null; }
    }
    // 前端 SDK 用 new Request(e,t) 构造请求，随后还会 new Request(旧Request,{signal})。
    // 在构造阶段就把字符串 URL 补成门户前缀，后续重建出来的 URL 天然带前缀，
    // fetch 就不必再重建 Request——手机 WebView 上最容易在这一步丢 body 或直接失败。
    try{
      var _R=window.Request;
      if(_R){
        var NR=function(input,init){
          try{ if(typeof input==="string")input=fix(input); }catch(e){}
          return new _R(input,init);
        };
        NR.prototype=_R.prototype;
        window.Request=NR;
      }
    }catch(e){}
    // 失效会话自愈：手机端保存了上次打开的会话地址，会话被删后应用拿到 404，
    // 界面只显示标题和旧消息、输入框直接不渲染（表现为「历史上一直修不好的手机端」）。
    // 这里在会话详情请求返回 404 时清掉本地「上次路由」并回到应用首页；
    // 用 sessionStorage 做一次性保护，避免任何情况下形成重定向循环。
    function staleSession(){
      try{
        if(sessionStorage.getItem("__gw_stale_route")==="1")return;
        sessionStorage.setItem("__gw_stale_route","1");
      }catch(e){}
      try{
        for(var i=localStorage.length-1;i>=0;i--){
          var k=localStorage.key(i);
          if(k&&/last-route|last_route/i.test(k))localStorage.removeItem(k);
        }
      }catch(e){}
      setTimeout(function(){
        try{
          // Rune 前端不把会话 id 放进 location.pathname，这里不再按路径判断：
          // 只要上次路由指向已失效的会话，就直接回到应用首页（首页会重新拉会话列表）。
          if(location.pathname !== PB+"/" && location.pathname !== PB) location.href=PB+"/";
        }catch(e){}
      },700);
    }
    function maybeStale(u,p){
      try{
        if(p&&p.then){
          p.then(null,function(e){ rep("fetchrej",((e&&e.message)||String(e)).slice(0,220)); });
        }
        // 会话详情请求可能带 ?location[directory]=... 查询串，这里不能以 / 或 ? 结尾锚定，
        // 否则失效会话 404 时永远不触发自愈，界面会一直停在打不开的旧会话里。
        if(p&&p.then&&u&&/\/api\/session\/[^/?]+(\?|$)/.test(u)){
          return p.then(function(res){
            try{ if(res&&res.status===404)staleSession(); }catch(e){}
            return res;
          });
        }
      }catch(e){}
      return p;
    }
    window.__gwApi={};
    var _f=window.fetch;
    if(_f){
      window.fetch=function(input,init){
        try{
          var _eu=(typeof input==="string")?fix(input):((input&&input.url)?fix(input.url):"");
          try{
            var _m=(_eu||"").match(/\/api\/([A-Za-z0-9_.-]+)/);
            if(_m){var _k=_m[1];window.__gwApi[_k]=(window.__gwApi[_k]||0)+1;}
          }catch(e){}
          if(_eu&&isEventUrl(_eu)){ var _ss=sseSubscribe(_eu); if(_ss)return _ss; }
          // 命中预取副本：直接用内存字节应答，不再走网络
          try{
            var _isGet=(typeof input==="string")?(!init||!init.method||String(init.method).toUpperCase()==="GET"):(input&&String(input.method||"GET").toUpperCase()==="GET");
            var _pk=_eu?_preKey(_eu):"";
            if(_isGet&&_pre[_pk]){
              var _pc=_pre[_pk], _ph=new Headers();
              if(_pc.ct)_ph.set("Content-Type",_pc.ct);
              return Promise.resolve(new Response(_pc.buf.slice(0),{status:200,statusText:"OK",headers:_ph}));
            }
          }catch(e){}
          // 门户(fnOS 统一网关)靠 cookie 认人；2.6.0 前端(Rune/WASM)的请求带 credentials:"omit"，
          // 浏览器不带 cookie → fnOS 网关认不出会话 → API 被拦/跳登录页 → 应用判 Unreachable/Auth。
          // 这里对同源请求把 credentials 强制回 "include"（等价于 2.5.x 的默认行为）。
          if(typeof input==="string"){
            var _i2=init;
            if(!_i2||typeof _i2!=="object")_i2={credentials:"include"};
            else if(_i2.credentials&&_i2.credentials!=="include"){_i2={};for(var _k in init){_i2[_k]=init[_k];}_i2.credentials="include";}
            return maybeStale(_eu,_f.call(this,fix(input),_i2));
          }
          if(input&&input.url){
            var nu=fix(input.url);
            if(nu===input.url){
              var _r2=input;
              try{ if(input.credentials!=="include"){ _r2=new window.Request(input,{credentials:"include"}); } }catch(e){}
              return _f.call(this,_r2,init);
            }
            // Firefox 里 new Request(url, 旧Request) 会丢掉 POST body（cl=0），
            // Chromium 不会。这里把 body 读成文本，再用普通 fetch 发出：
            // URL 前缀照样补，请求体由浏览器重新序列化，避开浏览器差异。
            var self=this, req=input, p=null;
            try{ p=req.clone().text(); }catch(e){}
            if(!p){
              // 旧 WebView 可能没有 Request.clone()：退回重建，至少 URL 带前缀能到达应用，
              // 不会被门户根路径吞掉（此时若丢 body，网关侧还有空 body 兜底）。
              try{ return maybeStale(nu,_f.call(self,new window.Request(nu,req),init)); }catch(e2){ return maybeStale(nu,_f.call(self,req,init)); }
            }
            return p.then(function(txt){
              var opt={
                method:req.method, headers:req.headers,
                mode:req.mode, credentials:"include",
                cache:req.cache, redirect:req.redirect,
                referrer:req.referrer, integrity:req.integrity,
                keepalive:req.keepalive, signal:req.signal
              };
              if(req.method!=="GET"&&req.method!=="HEAD"){
                // 某些旧 WebView 对 Request.clone().text() 会返回空串，
                // 但原 Request 仍保留真实 body；不要把发送请求改成空 body。
                if(txt!==""||req.method!=="POST") opt.body=txt;
                else return maybeStale(nu,_f.call(self,new window.Request(nu,req),init));
              }
              return maybeStale(nu,_f.call(self,nu,opt));
            });
          }
        }catch(e){}
        return maybeStale(_eu,_f.call(this,input,init));
      };
    }
    var _o=XMLHttpRequest.prototype.open;
    XMLHttpRequest.prototype.open=function(m,u){try{arguments[1]=fix(u);}catch(e){}return _o.apply(this,arguments);};
    var _W=window.WebSocket;
    if(_W){
      var NW=function(url,proto){
        try{
          if(url&&typeof url==="object"&&typeof url.href==="string"){url=url.href;}
          if(typeof url==="string"&&(url.indexOf("ws://")===0||url.indexOf("wss://")===0)){
            var p=url.indexOf("://")+3,rest=url.slice(p),sl=rest.indexOf("/");
            url=sl<0?"/":rest.slice(sl);
          }
          url=fix(url);
        }catch(e){}
        return proto===undefined?new _W(url):new _W(url,proto);
      };
      NW.prototype=_W.prototype;
      NW.CONNECTING=_W.CONNECTING;NW.OPEN=_W.OPEN;NW.CLOSING=_W.CLOSING;NW.CLOSED=_W.CLOSED;
      window.WebSocket=NW;
    }
    var _WK=window.Worker;
    if(_WK){
      var NWk=function(u,o){try{u=fix(u);}catch(e){}return new _WK(u,o);};
      NWk.prototype=_WK.prototype;
      window.Worker=NWk;
    }
    var _E=window.EventSource;
    if(_E){
      var NE=function(u,c){try{u=fix(u);}catch(e){}return new _E(u,c);};
      NE.prototype=_E.prototype;
      window.EventSource=NE;
    }
    // Service Worker：上游自带 Workbox SW 注册在站点根作用域，会拦截请求并缓存页面，
    // 手机 APP 下表现为页面反复重载、事件流被拦断、一直转圈。网关已把 /sw.js 换成
    // 不拦截、不缓存的空 SW；这里再把历史注册全部注销，立即解除旧 SW 对该页面的控制。
    // 不在这里 reload：注销后请求立即改走网络，reload 只会让页面反复重载。
    try{
      if(navigator.serviceWorker&&navigator.serviceWorker.getRegistrations){
        navigator.serviceWorker.getRegistrations().then(function(rs){
          if(!rs||!rs.length)return;
          for(var i=0;i<rs.length;i++){try{rs[i].unregister();}catch(e){}}
        }).catch(function(){});
      }
    }catch(e){}

    // 自动打开项目：应用必须先打开项目，右上角「+ 新建会话」才可用。
    // 进入"还没有内容"状态时，自动点「添加项目」→ 按目录名点中弹层里的第一个文件夹。
    var _autoTried=0, _autoName=null;
    function _autoClickName(){
      if(sessionStorage.getItem("oc_auto_proj")==="1")return true;
      var name=_autoName||"我的项目";
      var els=Array.prototype.slice.call(document.querySelectorAll("body *")).filter(function(e){
        return (e.innerText||"").trim()===name && e.getBoundingClientRect().height<44;
      });
      if(!els.length)return false;
      try{ els[els.length-1].click(); }catch(e){}
      setTimeout(function(){
        var t=document.body.innerText||"";
        if(t.indexOf("创建")>=0 && t.indexOf("打开项目")<0) sessionStorage.setItem("oc_auto_proj","1");
      },400);
      return true;
    }
    function _autoOpenProject(){
      try{
        // 手机 / 内嵌 WebView 下自动点击容易误触界面控件，桌面保留自动打开项目，
        // 手机端交给用户手动点，行为与官方一致。
        var _ua=(navigator.userAgent||"").toLowerCase();
        if(/harmonyos|openharmony|arkweb|android|iphone|ipad/.test(_ua))return;
        if(sessionStorage.getItem("oc_auto_proj")==="1")return;
        var txt=document.body?document.body.innerText:"";
        if(!txt)return;
        if(txt.indexOf("通用")>=0&&txt.indexOf("提供商")>=0)return;   // 设置弹层开着，别乱点
        var hasDlg=txt.indexOf("打开项目")>=0;
        if(!hasDlg){
          if(txt.indexOf("创建一个会话以开始")<0&&txt.indexOf("还没有内容")<0)return;
          var btn=document.querySelector('[data-action="home-add-project"]');
          if(!btn||_autoTried)return;
          _autoTried=1; btn.click();
          fetch(fix("/find/file?query=&dirs=true&limit=50")).then(function(r){return r.json();}).then(function(arr){
            if(Array.isArray(arr)&&arr.length){
              var it=arr[0];
              _autoName=(typeof it==="string")?it.split("/").filter(Boolean).pop():(it.name||(it.path||"").split("/").filter(Boolean).pop()||null);
            }
          }).catch(function(){});
        }
        var n=0, iv=setInterval(function(){
          n++;
          _autoClickName();
          if(n>=12||sessionStorage.getItem("oc_auto_proj")==="1")clearInterval(iv);
        },800);
      }catch(e){}
    }
    setTimeout(_autoOpenProject,2600);

    // 项目目录提示：常驻显示实际完整路径（审核/用户都能直接看到文件在哪）。
    // 可见=绿色条；不可见=橙色条并给出修复指引。点击右侧 × 关闭。
    setTimeout(function(){
      try{
        fetch(fix("/gateway/status")).then(function(r){return r.json();}).then(function(st){
          if(!st || !st.workdir) return;
          var vis = (st.visible === true);
          var d = document.createElement("div");
          d.style.cssText = "position:fixed;left:0;right:0;top:0;z-index:2147483600;padding:5px 34px 5px 12px;font:12.5px/1.5 system-ui;text-align:left;box-shadow:0 1px 4px rgba(0,0,0,.25)";
          d.style.background = vis ? "#0f5132" : "#7c2d12";
          d.style.color = vis ? "#d1e7dd" : "#fff2e8";
          var x = document.createElement("span");
          x.textContent = "✕";
          x.style.cssText = "position:absolute;right:10px;top:4px;cursor:pointer;font-size:14px";
          x.onclick = function(){ d.remove(); };
          if(vis){
            d.appendChild(document.createTextNode("项目文件目录（完整路径）：" + st.workdir + " —— 可在 文件管理 → 我的文件 中直接查看与编辑"));
          }else{
            d.appendChild(document.createTextNode("项目目录尚未在「我的文件」中（当前：" + st.workdir + "）。修复：文件管理 新建文件夹 → 设置→应用→OpenCode→访问权限 授权（需管理员）→ 重启应用"));
          }
          d.appendChild(x);
          document.body.appendChild(d);
        }).catch(function(){});
      }catch(e){}
    },3000);



    // 预热：提前拉取服务商/智能体列表，缩短手机端首次进入的等待。
    setTimeout(function(){
      try{
        fetch(fix("/provider"),{cache:"force-cache"}).catch(function(){});
        fetch(fix("/agent"),{cache:"force-cache"}).catch(function(){});
      }catch(e){}
    },500);

    // 清理浏览器本地残留：失效的 session id、指向不可读目录的项目路径。
    // 这些只存在 localStorage / sessionStorage 里，服务端清不到；不清会每次打开
    // 都带着旧状态请求，反复出现「找不到此会话」「Expected object」。
    try{
      setTimeout(function(){
        var stores=[];
        try{ if(window.localStorage)stores.push(window.localStorage); }catch(e){}
        try{ if(window.sessionStorage)stores.push(window.sessionStorage); }catch(e){}
        var sid=(P0.match(/ses_[A-Za-z0-9]+/)||[])[0];
        if(sid){
          fetch(fix("/api/session/"+sid)).then(function(r){
            if(r.status!==404)return;
            for(var s=0;s<stores.length;s++){
              try{
                for(var i=stores[s].length-1;i>=0;i--){
                  var k=stores[s].key(i),v=stores[s].getItem(k)||"";
                  if(k.indexOf(sid)>=0||v.indexOf(sid)>=0)stores[s].removeItem(k);
                }
              }catch(e){}
            }
          }).catch(function(){});
        }
        fetch(fix("/gateway/status")).then(function(r){return r.json();}).then(function(st){
          var wd=st&&st.workdir;
          if(!wd)return;
          for(var s=0;s<stores.length;s++){
            try{
              for(var i=0;i<stores[s].length;i++){
                var k=stores[s].key(i),v=stores[s].getItem(k)||"";
                if(v.indexOf("/vol1/1000")>=0)stores[s].setItem(k,v.split("/vol1/1000").join(wd));
              }
            }catch(e){}
          }
        }).catch(function(){});
      },900);
    }catch(e){}
    // 停留在已失效的会话页（后端已无该 session）时，点发送只会得到 400。
    // 检测到提示后自动点「关闭标签页」回到列表，避免用户卡在这里。
    try{
      setTimeout(function(){
        var t=(document.body&&document.body.innerText)||"";
        if(t.indexOf("找不到此会话")<0&&t.indexOf("Session not found")<0&&t.indexOf("会话已不存在")<0)return;
        var bs=document.getElementsByTagName("button");
        for(var i=0;i<bs.length;i++){
          var tx=(bs[i].innerText||"")+" "+(bs[i].getAttribute("aria-label")||"");
          if(tx.indexOf("关闭标签页")>=0||/close\s*tab/i.test(tx)){bs[i].click();return;}
        }
      },1500);
    }catch(e){}
  }catch(e){}
})();`

// ShimScript 返回外链补丁脚本内容（外链才能通过页面 CSP 的 script-src 'self'）
func ShimScript() string { return RUNTIME_SHIM }

// injectShim 在 HTML 中注入外链补丁，并把首屏绝对路径改写为带前缀形式。
// <script type="module" src="/assets/..."> 这类资源在补丁执行前就被浏览器拉取，
// 必须在服务端改写，否则 404 白屏。
// 需要补前缀的绝对路径白名单（对齐 androidemu 的 STR_PATHS 思路）
var STR_PATHS = []string{"/assets/", "/api/", "/favicon", "/apple-touch-icon", "/site.webmanifest", "/global/", "/session", "/project", "/config", "/provider", "/find/", "/file", "/pty", "/mcp", "/experimental/", "/skill", "/shell", "/question/", "/permission/", "/integration/", "/model", "/location", "/reference", "/agent", "/command", "/path"}

// gwToken 由 gateway.go 在页面入口前写入（2.6.0 配对令牌）
var gwToken atomic.Value // string

func tokenTag() []byte {
	if v, ok := gwToken.Load().(string); ok && v != "" {
		// 2.6.0 页面带 CSP（script-src 'self'），内联脚本会被拦；改放 <meta>，由同源 shim 读取
		return []byte(`<meta name="x-gw-token" content="` + v + `">`)
	}
	return nil
}

func injectShim(body []byte) []byte {
	body = rewriteAbsPaths(body, []byte(`="/`), []byte(`="`+PREFIX+`/`))
	body = rewriteAbsPaths(body, []byte(`url(/`), []byte(`url(`+PREFIX+`/`))
	for _, p := range STR_PATHS {
		body = rewriteAbsPaths(body, []byte(`"`+p), []byte(`"`+PREFIX+p))
		body = rewriteAbsPaths(body, []byte(`'`+p), []byte(`'`+PREFIX+p))
	}
	// 固定标题栏：钉在顶部 + 禁页面级滚动（应用为全高布局，视图切换时不再整体上跳）
	// 顶部留白：应用自绘标题栏贴到窗口边角太挤，加 8px 内边距（border-box 防溢出）
	css := []byte(`<style>#root{padding-top:8px!important;box-sizing:border-box!important}[role="dialog"],[data-slot*="dialog"],[data-component*="dialog"],[data-component*="popover"],[data-slot*="popover"],[data-component*="menu"],[data-slot*="menu"]{max-height:92vh!important;overflow-y:auto!important}</style>`)
	tt := tokenTag()
	if bytesContains(body, "app_bg.wasm") || bytesContains(body, "boot.js") {
		// 2.6.0 Rune 页面：用 new URL('./', location.href) 推导服务根，必须保留原路径
		tt = append(tt, []byte(`<meta name="x-gw-rune" content="1">`)...)
	}
	tag := make([]byte, 0, len(tt)+128)
	tag = append(tag, tt...)
	tag = append(tag, []byte(`<base href="`+PREFIX+`/">`+string(css)+`<script src="`+PREFIX+`/__gw_shim.js"></script>`)...)
	for _, marker := range [][]byte{[]byte("<head>"), []byte("<head "), []byte("<html>"), []byte("<html ")} {
		idx := indexOfCI(body, marker)
		if idx >= 0 {
			pos := idx + len(marker)
			// 2.6.0 起首页没有 <head>（Rune/WASM 应用）：退回匹配 <html lang=...> 时
			// 必须插到标签闭合的 > 之后，否则注入内容会变成 <html> 的属性，页面结构被破坏。
			if k := indexOfBytes(body[pos:], []byte(">")); k >= 0 {
				pos = pos + k + 1
			}
			out := make([]byte, 0, len(body)+len(tag))
			out = append(out, body[:pos]...)
			out = append(out, tag...)
			out = append(out, body[pos:]...)
			return out
		}
	}
	out := make([]byte, 0, len(body)+len(tag))
	out = append(out, tag...)
	out = append(out, body...)
	return out
}

// rewriteAbsPaths 把 "/x 形式的绝对路径补上前缀；已带前缀的不重复加
func rewriteAbsPaths(body, from, to []byte) []byte {
	out := make([]byte, 0, len(body)+64)
	i := 0
	for {
		j := indexOfBytes(body[i:], from)
		if j < 0 {
			out = append(out, body[i:]...)
			return out
		}
		j += i
		out = append(out, body[i:j]...)
		out = append(out, to...)
		k := j + len(from)
		if len(body) >= k+len(PREFIX)+1 && string(body[k:k+len(PREFIX)]) == PREFIX && body[k+len(PREFIX)] == '/' {
			k += len(PREFIX) + 1
		}
		i = k
	}
}

func bytesContains(h []byte, sub string) bool { return indexOfBytes(h, []byte(sub)) >= 0 }

func indexOfBytes(h, n []byte) int {
	if len(n) == 0 || len(h) < len(n) {
		return -1
	}
	for i := 0; i+len(n) <= len(h); i++ {
		match := true
		for j := range n {
			if h[i+j] != n[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func indexOfCI(haystack, needle []byte) int {
	n := len(needle)
	if n == 0 || len(haystack) < n {
		return -1
	}
	limit := len(haystack) - n
	for i := 0; i <= limit; i++ {
		match := true
		for j := 0; j < n; j++ {
			a := haystack[i+j]
			b := needle[j]
			if a >= 'A' && a <= 'Z' {
				a += 32
			}
			if a != b {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}
