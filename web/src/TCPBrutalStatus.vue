<script setup lang="ts">
import {computed} from 'vue'
import type {Node} from './api'
const props=defineProps<{node?:Partial<Node>;exit?:boolean}>()
const state=computed(()=>props.exit?props.node?.exit_tcp_brutal_status:props.node?.client_tcp_brutal_status)
const label=computed(()=>{
 if(!props.node?.online)return '离线'
 if(!state.value)return (props.node.protocol_version??0)<41?'需升级 Agent 才能上报':'等待上报'
 if(!state.value.enabled)return '未启用'
 if(state.value.failed)return state.value.managed?'部分设置失败':'设置失败，请检查内核模块和权限'
 return state.value.managed?'已生效':'等待业务连接'
})
</script>
<template>
 <small v-if="node" class="field-tip" :class="{danger:node.online && state?.failed}">
  {{exit?'出口':'入口'}} · {{label}}<template v-if="node.online && state"> · 托管 {{state.managed||0}}<template v-if="state.failed"> · 失败 {{state.failed}}</template></template>
 </small>
</template>
