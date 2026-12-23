// Uses fixture APIs only; no real node or account is modified.
const {chromium}=require('playwright');const assert=require('node:assert/strict');
const http=require('node:http');const fs=require('node:fs');const path=require('node:path');
const root=path.resolve(__dirname,'../web/dist');
const server=http.createServer((req,res)=>{
 let name=new URL(req.url,'http://localhost').pathname;if(name==='/admin/nodes')name='/pages/admin_nodes.html';
 const file=path.resolve(root,'.'+name);if(!file.startsWith(root+path.sep)||!fs.existsSync(file)){res.writeHead(404);res.end();return}
 res.setHeader('Content-Type',({'.html':'text/html; charset=utf-8','.js':'text/javascript; charset=utf-8','.css':'text/css','.svg':'image/svg+xml'})[path.extname(file)]||'application/octet-stream');fs.createReadStream(file).pipe(res);
});
(async()=>{
 await new Promise(resolve=>server.listen(0,'127.0.0.1',resolve));
 const browser=await chromium.launch({headless:true,...(process.env.NEKOPASS_BROWSER?{executablePath:process.env.NEKOPASS_BROWSER}:{})});
 try{
  const fixture=(id,name)=>({id,name,enabled:false,online:false,group_ids:[],ingress_enabled:true,tunnel_exit_enabled:false,tunnel_security:'none',active_connections:0,applied_revision:1,config_revision:10,sync_error:'',tls:{},update_supported:false});
  let nodes=[{...fixture(9,'历史节点'),enabled:true,online:true},fixture(10,'未使用节点'),fixture(11,'同步超时节点')];const deletes=[],errors=[];
  const page=await browser.newPage();page.on('pageerror',e=>errors.push(e.message));
  await page.route('**/api/v1/**',async route=>{
   const req=route.request(),url=new URL(req.url());
   if(req.method()==='DELETE'){
    deletes.push(url.pathname+url.search);const id=Number(url.pathname.split('/').at(-1));
    if(id===11)return route.fulfill({status:409,json:{error:'停用配置尚未同步，节点和规则已保留'}});
    nodes=nodes.filter(n=>n.id!==id);return route.fulfill({json:{ok:true}});
   }
   if(url.pathname.endsWith('/me'))return route.fulfill({json:{id:1,username:'fixture',is_admin:true}});
   if(url.pathname==='/api/v1/admin/nodes')return route.fulfill({json:nodes});
   if(url.pathname==='/api/v1/admin/node-groups')return route.fulfill({json:[]});
   return route.fulfill({json:{site_name:'Nekopass'}});
  });
  await page.goto('http://127.0.0.1:'+server.address().port+'/admin/nodes');
  const row=name=>page.getByRole('row').filter({hasText:name});
  async function start(name,action='删除'){
   await row(name).getByRole('button',{name:'删除',exact:true}).click();
   const dialog=page.getByRole('dialog',{name:'确认删除',exact:true});
   const message=await dialog.innerText();
   assert.ok(message.includes(name));assert.match(message,/停用并删除/);assert.match(message,/入口或出口/);
   assert.match(message,/最后一个入口/);assert.match(message,/入口组还有其他入口/);assert.match(message,/历史用量保留/);
   await dialog.getByRole('button',{name:action,exact:true}).click();await dialog.waitFor({state:'hidden'});
  }
  await start('历史节点','取消');assert.equal(deletes.length,0);assert.ok(await row('历史节点').isVisible());
  await start('历史节点');await row('历史节点').waitFor({state:'hidden'});
  await start('未使用节点');await row('未使用节点').waitFor({state:'hidden'});
  await start('同步超时节点');await page.getByText('停用配置尚未同步，节点和规则已保留',{exact:true}).waitFor();
  assert.ok(await row('同步超时节点').isVisible());
  assert.deepEqual(deletes,[9,10,11].map(id=>'/api/v1/admin/nodes/'+id+'?cascade=true'));
  assert.deepEqual(errors,[]);console.log('PASS single-confirmation node deletion, cancellation and sync error');
 }finally{await browser.close();await new Promise(resolve=>server.close(resolve))}
})().catch(e=>{console.error(e);server.close();process.exitCode=1});
