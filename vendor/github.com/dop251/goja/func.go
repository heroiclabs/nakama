package goja

import (
	"fmt"
	"reflect"
	"slices"

	"github.com/dop251/goja/unistring"
)

type resultType uint8

const (
	resultNormal resultType = iota
	resultYield
	resultYieldRes      // a yield that expects a value in return
	resultYieldDelegate // yield*
	resultYieldDelegateRes
	resultAwait
)

// used both as an instruction and as a Value
type yieldMarker struct {
	valueNull
	resultType resultType
}

var (
	await = &yieldMarker{resultType: resultAwait}

	yield            = &yieldMarker{resultType: resultYield}
	yieldRes         = &yieldMarker{resultType: resultYieldRes}
	yieldDelegate    = &yieldMarker{resultType: resultYieldDelegate}
	yieldDelegateRes = &yieldMarker{resultType: resultYieldDelegateRes}
	yieldEmpty       = &yieldMarker{resultType: resultYield}
)

// AsyncContextTracker is a handler that allows to track an async execution context to ensure it remains
// consistent across all callback invocations.
// Whenever a Promise reaction job is scheduled the Grab method is called. It is supposed to return the
// current context. The same context will be supplied to the Resumed method before the reaction job is
// executed. The Exited method is called after the reaction job is finished.
// This means that for each invocation of the Grab method there will be exactly one subsequent invocation
// of Resumed and then Exited methods (assuming the Promise is fulfilled or rejected). Also, the Resumed/Exited
// calls cannot be nested, so Exited can simply clear the current context instead of popping from a stack.
// Note, this works for both async functions and regular Promise.then()/Promise.catch() callbacks.
// See TestAsyncContextTracker for more insight.
//
// To register it call Runtime.SetAsyncContextTracker().
type AsyncContextTracker interface {
	Grab() (trackingObject interface{})
	Resumed(trackingObject interface{})
	Exited()
}

type funcObjectImpl interface {
	source() String
}

type baseFuncObject struct {
	baseObject

	// These are set when the properties exist and have the default attributes (i.e. non-writable, non-enumerable, configurable).
	// If the attributes change, these are set to nil and the property is added to baseObject.values as normal.
	lenProp, nameProp Value

	callFn      func(FunctionCall) Value
	constructFn func(args []Value, newTarget *Object) *Object
}

type baseJsFuncObject struct {
	baseFuncObject

	stash   *stash
	privEnv *privateEnv

	prg    *Program
	src    string
	strict bool
}

type funcObject struct {
	baseJsFuncObject
}

type generatorFuncObject struct {
	baseJsFuncObject
}

type asyncFuncObject struct {
	baseJsFuncObject
}

type classFuncObject struct {
	baseJsFuncObject
	initFields   *Program
	computedKeys []Value

	privateEnvType *privateEnvType
	privateMethods []Value

	derived bool
}

type methodFuncObject struct {
	baseJsFuncObject
	homeObject *Object
}

type generatorMethodFuncObject struct {
	methodFuncObject
}

type asyncMethodFuncObject struct {
	methodFuncObject
}

type arrowFuncObject struct {
	baseJsFuncObject
	funcObj   *Object
	newTarget Value
}

type asyncArrowFuncObject struct {
	arrowFuncObject
}

type nativeFuncObject struct {
	baseFuncObject
}

// iteratorNextFunction contains a special shortcut which can be used to get the next iterator result without
// creating an IteratorResult object. This saves memory for for-of loops.
type iteratorNextFunction struct {
	nativeFuncObject
	getNextResult func(this *Object) func(Value) (Value, bool)
}

type wrappedFuncObject struct {
	nativeFuncObject
	wrapped reflect.Value
}

type boundFuncObject struct {
	nativeFuncObject
	wrapped *Object
}

type generatorState uint8

const (
	genStateUndefined generatorState = iota
	genStateSuspendedStart
	genStateExecuting
	genStateSuspendedYield
	genStateSuspendedYieldRes
	genStateCompleted
)

type generatorObject struct {
	baseObject
	gen       generator
	delegated *iteratorRecord
	state     generatorState
}

func (f *nativeFuncObject) source() String {
	return newStringValue(fmt.Sprintf("function %s() { [native code] }", nilSafe(f.getStr("name", nil)).toString()))
}

func (f *nativeFuncObject) export(*objectExportCtx) interface{} {
	return f.callFn
}

func (f *wrappedFuncObject) exportType() reflect.Type {
	return f.wrapped.Type()
}

func (f *wrappedFuncObject) export(*objectExportCtx) interface{} {
	return f.wrapped.Interface()
}

func (f *funcObject) _addProto(n unistring.String) Value {
	if n == "prototype" {
		if _, exists := f.values[n]; !exists {
			return f.addPrototype()
		}
	}
	return nil
}

// _addProtoBeforeChange makes sure the lazy "prototype" property keeps its place
// in the own-key order before another own property is added, redefined or deleted.
func (f *funcObject) _addProtoBeforeChange(n unistring.String) {
	if n == "prototype" {
		f._addProto(n)
	} else {
		f._materializePropNames()
	}
}

func (f *funcObject) hasAndGetStr(name unistring.String, receiver Value) (Value, bool) {
	return f.hasAndGetOwnStr(name, f.getOwnPropStr(name), receiver)
}

func (f *funcObject) getStr(p unistring.String, receiver Value) Value {
	return f.getStrWithOwnProp(f.getOwnPropStr(p), p, receiver)
}

func (f *funcObject) getOwnPropStr(name unistring.String) Value {
	if v := f._addProto(name); v != nil {
		return v
	}

	return f.baseJsFuncObject.getOwnPropStr(name)
}

func (f *funcObject) setOwnStr(name unistring.String, val Value, throw bool) bool {
	f._addProtoBeforeChange(name)
	return f.baseJsFuncObject.setOwnStr(name, val, throw)
}

func (f *funcObject) setForeignStr(name unistring.String, val, receiver Value, throw bool) (bool, bool) {
	return f._setForeignStr(name, f.getOwnPropStr(name), val, receiver, throw)
}

func (f *funcObject) defineOwnPropertyStr(name unistring.String, descr PropertyDescriptor, throw bool) bool {
	f._addProtoBeforeChange(name)
	return f.baseJsFuncObject.defineOwnPropertyStr(name, descr, throw)
}

func (f *funcObject) deleteStr(name unistring.String, throw bool) bool {
	f._addProtoBeforeChange(name)
	return f.baseJsFuncObject.deleteStr(name, throw)
}

func (f *funcObject) addPrototype() Value {
	proto := f.val.runtime.newBaseObjectVal()
	proto.self._putProp("constructor", f.val, true, false, true)
	// Whenever propNames is materialised for an ordinary function, "prototype" is
	// added to it by _materializePropNames(), so its position is already correct.
	f._materializePropNames()
	f.baseObject._prepareValues()
	prop := valueProp(proto, true, false, false)
	f.values["prototype"] = prop
	return prop
}

func (f *funcObject) hasOwnPropertyStr(name unistring.String) bool {
	if f.baseJsFuncObject.hasOwnPropertyStr(name) {
		return true
	}

	if name == "prototype" {
		return true
	}
	return false
}

func (f *funcObject) _materializePropNames() {
	if f.baseFuncObject._materializePropNames() {
		f.propNames = append(f.propNames, "prototype")
	}
}

func (f *funcObject) stringKeys(all bool, accum []Value) []Value {
	accum = f.baseJsFuncObject.stringKeys(all, accum)
	if all && f.propNames == nil {
		// No own property has been added or changed yet, so the base implementation
		// returned only "length" and "name". The lazy "prototype" goes after them.
		accum = append(accum, asciiString("prototype"))
	}
	return accum
}

func (f *funcObject) iterateStringKeys() iterNextFunc {
	if _, exists := f.values["prototype"]; !exists {
		f.addPrototype()
	}
	return f.baseJsFuncObject.iterateStringKeys()
}

func (f *baseFuncObject) createInstance(newTarget *Object) *Object {
	r := f.val.runtime
	if newTarget == nil {
		newTarget = f.val
	}
	proto := r.getPrototypeFromCtor(newTarget, nil, r.global.ObjectPrototype)

	return f.val.runtime.CreateObject(proto)
}

func (f *baseFuncObject) getOwnPropStr(p unistring.String) Value {
	if ownDesc := f._getShapePropPtr(p); ownDesc != nil && *ownDesc != nil {
		return &valueProperty{
			value:        *ownDesc,
			configurable: true,
		}
	}
	return f.baseObject.getOwnPropStr(p)
}

func (f *baseFuncObject) getStr(p unistring.String, receiver Value) Value {
	if ownDesc := f._getShapePropPtr(p); ownDesc != nil && *ownDesc != nil {
		return *ownDesc
	}
	return f.baseObject.getStr(p, receiver)
}

func (f *baseFuncObject) _getShapePropPtr(p unistring.String) *Value {
	switch p {
	case "length":
		return &f.lenProp
	case "name":
		return &f.nameProp
	}
	return nil
}

func (f *baseFuncObject) _materializePropNames() bool {
	if f.propNames == nil {
		if f.lenProp != nil {
			f.propNames = append(f.propNames, "length")
		}
		if f.nameProp != nil {
			f.propNames = append(f.propNames, "name")
		}
		return true
	}
	return false
}

func (f *baseFuncObject) _prepareValues() {
	f.baseObject._prepareValues()
	f._materializePropNames()
}

func (f *baseFuncObject) setOwnStr(p unistring.String, v Value, throw bool) bool {
	ownDesc := f._getShapePropPtr(p)
	if ownDesc != nil && *ownDesc != nil {
		f.val.runtime.typeErrorResult(throw, "Cannot assign to read only property '%s'", p)
		return false
	}

	f._prepareValues()
	return f.baseObject.setOwnStr(p, v, throw)
}

func (f *baseFuncObject) setForeignStr(name unistring.String, val, receiver Value, throw bool) (bool, bool) {
	ownDesc := f._getShapePropPtr(name)
	if ownDesc != nil && *ownDesc != nil {
		f.val.runtime.typeErrorResult(throw, "Cannot assign to read only property '%s'", name)
		return false, true
	}
	return f._setForeignStr(name, f.baseObject.getOwnPropStr(name), val, receiver, throw)
}

func (f *baseFuncObject) hasOwnPropertyStr(p unistring.String) bool {
	ownDesc := f._getShapePropPtr(p)
	if ownDesc != nil && *ownDesc != nil {
		return true
	}

	return f.baseObject.hasOwnPropertyStr(p)
}

func (f *baseFuncObject) defineOwnPropertyStr(name unistring.String, desc PropertyDescriptor, throw bool) bool {
	ownDesc := f._getShapePropPtr(name)
	if ownDesc != nil && *ownDesc != nil {
		if desc.Configurable != FLAG_FALSE && desc.Writable != FLAG_TRUE && desc.Enumerable != FLAG_TRUE && desc.IsData() {
			// compatible, just the value changed
			*ownDesc = desc.Value
			return true
		}
		if v, ok := f.baseObject._defineOwnProperty(name, nil, &valueProperty{
			value:        *ownDesc,
			configurable: true,
		}, desc, throw); ok {
			f._prepareValues()
			f.values[name] = v
			*ownDesc = nil
			return true
		}
		return false
	}

	f._prepareValues()
	return f.baseObject.defineOwnPropertyStr(name, desc, throw)
}

func (f *baseFuncObject) deleteStr(name unistring.String, throw bool) bool {
	ownDesc := f._getShapePropPtr(name)
	if ownDesc != nil && *ownDesc != nil {
		*ownDesc = nil
		f._materializePropNames()
		f._delete(name)
		return true
	}

	return f.baseObject.deleteStr(name, throw)
}

func (f *baseFuncObject) _deoptimizeProps() {
	emptyPropNames := f.propNames == nil
	if f.values == nil {
		f.values = make(map[unistring.String]Value, 2)
	}
	if f.lenProp != nil {
		if emptyPropNames {
			f.propNames = append(f.propNames, "length")
		}
		f.values["length"] = &valueProperty{
			value:        f.lenProp,
			configurable: true,
		}
		f.lenProp = nil
	}
	if f.nameProp != nil {
		if emptyPropNames {
			f.propNames = append(f.propNames, "name")
		}
		f.values["name"] = &valueProperty{
			value:        f.nameProp,
			configurable: true,
		}
		f.nameProp = nil
	}
}

func (f *baseFuncObject) iterateStringKeys() iterNextFunc {
	// Because Object.freeze() updates valueProperties returned by the iterator we have to deoptimise here
	f._deoptimizeProps()
	return f.baseObject.iterateStringKeys()
}

func (f *baseFuncObject) stringKeys(all bool, keys []Value) []Value {
	if f.propNames == nil {
		if all {
			keys = append(keys, stringValueLength, stringValueName)
		}
		return keys
	}
	f.ensurePropOrder()
	keys = slices.Grow(keys, len(f.propNames))
	if all {
		for _, k := range f.propNames {
			keys = append(keys, stringValueFromRaw(k))
		}
	} else {
		for _, k := range f.propNames {
			prop := f.getOwnPropStr(k)
			if prop == nil {
				// A lazy property whose key is reserved in propNames but whose value
				// has not been created yet. The only such property is
				// funcObject.prototype, which is non-enumerable, so it must not be
				// included here. This relies on it being the only nil-valued entry;
				// an enumerable lazy property would need its own handling.
				continue
			}
			if prop, ok := prop.(*valueProperty); ok && !prop.enumerable {
				continue
			}
			keys = append(keys, stringValueFromRaw(k))
		}
	}
	return keys
}

func (f *baseFuncObject) _putProp(name unistring.String, value Value, writable, enumerable, configurable bool) Value {
	ownDesc := f._getShapePropPtr(name)
	if ownDesc != nil && *ownDesc != nil {
		if !writable && !enumerable && configurable {
			*ownDesc = value
			return &valueProperty{
				value:        value,
				writable:     writable,
				enumerable:   enumerable,
				configurable: configurable,
			}
		}
		*ownDesc = nil
	}
	f._prepareValues()

	return f.baseObject._putProp(name, value, writable, enumerable, configurable)
}

func (f *baseJsFuncObject) source() String {
	return newStringValue(f.src)
}

func (f *baseJsFuncObject) construct(args []Value, newTarget *Object) *Object {
	if newTarget == nil {
		newTarget = f.val
	}
	r := f.val.runtime
	proto := r.getPrototypeFromCtor(newTarget, nil, r.global.ObjectPrototype)

	obj := f.val.runtime.CreateObject(proto)
	ret := f.call(FunctionCall{
		This:      obj,
		Arguments: nilSafeArgs(args),
	}, newTarget)

	if ret, ok := ret.(*Object); ok {
		return ret
	}
	return obj
}

func (f *classFuncObject) Call(FunctionCall) Value {
	panic(f.val.runtime.NewTypeError("Class constructor cannot be invoked without 'new'"))
}

func (f *classFuncObject) init(name unistring.String, length Value) {
	f.baseJsFuncObject.init(name, length)
	f.callFn, f.constructFn = f.Call, f.construct
}

func (f *classFuncObject) vmCall(vm *vm, n int) {
	f.Call(FunctionCall{This: _undefined})
}

func (f *classFuncObject) exportType() reflect.Type {
	return reflectTypeCtor
}

func (f *classFuncObject) Construct(ccall ConstructorCall) *Object {
	return f.construct(ccall.Arguments, ccall.NewTarget)
}

func (f *classFuncObject) export(*objectExportCtx) interface{} {
	return f.Construct
}

func (f *classFuncObject) createInstance(args []Value, newTarget *Object) (instance *Object) {
	if f.derived {
		if ctor := f.prototype.self.assertConstructor(); ctor != nil {
			instance = ctor(nilSafeArgs(args), newTarget)
		} else {
			panic(f.val.runtime.NewTypeError("Super constructor is not a constructor"))
		}
	} else {
		instance = f.baseFuncObject.createInstance(newTarget)
	}
	return
}

func (f *classFuncObject) _initFields(instance *Object) {
	if f.privateEnvType != nil {
		if len(f.privateMethods) > 0 && !instance.self.isExtensible() {
			panic(f.val.runtime.NewTypeError("Cannot add private methods to non-extensible object"))
		}
		penv := instance.self.getPrivateEnv(f.privateEnvType, true)
		penv.methods = f.privateMethods
	}
	if f.initFields != nil {
		vm := f.val.runtime.vm
		vm.pushCtx()
		vm.prg = f.initFields
		vm.stash = f.stash
		vm.privEnv = f.privEnv
		vm.newTarget = nil
		// enterFunc derives the stack base from vm.args, which otherwise still
		// holds the argument count of whichever function is executing 'new'.
		vm.args = 0

		// so that 'super' base could be correctly resolved (including from direct eval())
		vm.push(f.val)

		vm.sb = vm.sp
		vm.push(instance)
		vm.pc = 0
		ex := vm.runTry()
		vm.popCtx()
		if ex != nil {
			panic(ex)
		}
		vm.sp -= 2
	}
}

func (f *classFuncObject) construct(args []Value, newTarget *Object) *Object {
	if newTarget == nil {
		newTarget = f.val
	}
	if f.prg == nil {
		instance := f.createInstance(args, newTarget)
		f._initFields(instance)
		return instance
	} else {
		var instance *Object
		var thisVal Value
		if !f.derived {
			instance = f.createInstance(args, newTarget)
			f._initFields(instance)
			thisVal = instance
		}
		ret := f._call(args, newTarget, thisVal)

		if ret, ok := ret.(*Object); ok {
			return ret
		}
		if f.derived {
			r := f.val.runtime
			if ret != _undefined {
				panic(r.NewTypeError("Derived constructors may only return object or undefined"))
			}
			if v := r.vm.stack[r.vm.sp+1]; v != nil { // using residual 'this' value (a bit hacky)
				instance = r.toObject(v)
			} else {
				panic(r.newError(r.getReferenceError(), "Must call super constructor in derived class before returning from derived constructor"))
			}
		}
		return instance
	}
}

func (f *baseJsFuncObject) Call(call FunctionCall) Value {
	return f.call(call, nil)
}

func (f *arrowFuncObject) Call(call FunctionCall) Value {
	return f._call(call.Arguments, f.newTarget, nil)
}

func (f *baseJsFuncObject) __call(args []Value, newTarget, this Value) (Value, *Exception) {
	vm := f.val.runtime.vm

	vm.stack.expand(vm.sp + len(args) + 1)
	vm.stack[vm.sp] = f.val
	vm.sp++
	vm.stack[vm.sp] = this
	vm.sp++
	for _, arg := range args {
		if arg != nil {
			vm.stack[vm.sp] = arg
		} else {
			vm.stack[vm.sp] = _undefined
		}
		vm.sp++
	}

	vm.pushTryFrame(tryPanicMarker, -1)
	defer vm.popTryFrame()

	var needPop bool
	if vm.prg != nil {
		vm.pushCtx()
		vm.callStack = append(vm.callStack, context{pc: -2}) // extra frame so that run() halts after ret
		needPop = true
	} else {
		vm.pc = -2
		vm.pushCtx()
	}

	vm.args = len(args)
	vm.prg = f.prg
	vm.stash = f.stash
	vm.privEnv = f.privEnv
	vm.newTarget = newTarget
	vm.pc = 0
	for {
		ex := vm.runTryInner()
		if ex != nil {
			return nil, ex
		}
		if vm.halted() {
			break
		}
	}
	if needPop {
		vm.popCtx()
	}

	return vm.pop(), nil
}

func (f *baseJsFuncObject) _call(args []Value, newTarget, this Value) Value {
	res, ex := f.__call(args, newTarget, this)
	if ex != nil {
		panic(ex)
	}
	return res
}

func (f *baseJsFuncObject) call(call FunctionCall, newTarget Value) Value {
	return f._call(call.Arguments, newTarget, call.This)
}

func (f *baseJsFuncObject) export(*objectExportCtx) interface{} {
	return f.callFn
}

func (f *baseFuncObject) exportType() reflect.Type {
	return reflectTypeFunc
}

func (f *baseFuncObject) typeOf() String {
	return stringFunction
}

func (f *baseFuncObject) assertCallable() (func(FunctionCall) Value, bool) {
	return f.callFn, f.callFn != nil
}

func (f *baseFuncObject) assertConstructor() func(args []Value, newTarget *Object) *Object {
	return f.constructFn
}

func (f *baseJsFuncObject) init(name unistring.String, length Value) {
	f.baseFuncObject.init(name, length)
	f.callFn = f.Call
}

func (f *funcObject) init(name unistring.String, length Value) {
	f.baseJsFuncObject.init(name, length)
	f.constructFn = f.construct
}

func (f *baseJsFuncObject) vmCall(vm *vm, n int) {
	vm.pushCtx()
	vm.args = n
	vm.prg = f.prg
	vm.stash = f.stash
	vm.privEnv = f.privEnv
	vm.pc = 0
	vm.stack[vm.sp-n-1], vm.stack[vm.sp-n-2] = vm.stack[vm.sp-n-2], vm.stack[vm.sp-n-1]
}

func (f *arrowFuncObject) init(name unistring.String, length Value) {
	f.baseJsFuncObject.init(name, length)
	f.callFn = f.Call
}

func (f *arrowFuncObject) vmCall(vm *vm, n int) {
	vm.pushCtx()
	vm.args = n
	vm.prg = f.prg
	vm.stash = f.stash
	vm.privEnv = f.privEnv
	vm.pc = 0
	vm.stack[vm.sp-n-1], vm.stack[vm.sp-n-2] = nil, vm.stack[vm.sp-n-1]
	vm.newTarget = f.newTarget
}

func (f *baseFuncObject) init(name unistring.String, length Value) {
	f.lenProp = length
	f.nameProp = stringValueFromRaw(name)
}

func hasInstance(val *Object, v Value) bool {
	if v, ok := v.(*Object); ok {
		o := val.self.getStr("prototype", nil)
		if o1, ok := o.(*Object); ok {
			for {
				v = v.self.proto()
				if v == nil {
					return false
				}
				if o1 == v {
					return true
				}
			}
		} else {
			panic(val.runtime.NewTypeError("prototype is not an object"))
		}
	}

	return false
}

func (f *baseFuncObject) hasInstance(v Value) bool {
	return hasInstance(f.val, v)
}

func (f *nativeFuncObject) defaultConstruct(ccall func(ConstructorCall) *Object, args []Value, newTarget *Object) *Object {
	obj := f.createInstance(newTarget)
	ret := ccall(ConstructorCall{
		This:      obj,
		Arguments: nilSafeArgs(args),
		NewTarget: newTarget,
	})

	if ret != nil {
		return ret
	}
	return obj
}

func (f *nativeFuncObject) vmCall(vm *vm, n int) {
	if f.callFn != nil {
		vm.pushCtx()
		vm.prg = nil
		vm.sb = vm.sp - n // so that [sb-1] points to the callee
		ret := f.callFn(FunctionCall{
			Arguments: vm.stack[vm.sp-n : vm.sp],
			This:      vm.stack[vm.sp-n-2],
		})
		if ret == nil {
			ret = _undefined
		}
		vm.stack[vm.sp-n-2] = ret
		vm.popCtx()
	} else {
		vm.stack[vm.sp-n-2] = _undefined
	}
	vm.sp -= n + 1
	vm.pc++
}

func (f *boundFuncObject) hasInstance(v Value) bool {
	return instanceOfOperator(v, f.wrapped)
}

func (f *baseJsFuncObject) prepareForVmCall(call FunctionCall) {
	vm := f.val.runtime.vm
	args := call.Arguments
	vm.stack.expand(vm.sp + len(args) + 1)
	vm.stack[vm.sp] = call.This
	vm.sp++
	vm.stack[vm.sp] = f.val
	vm.sp++
	for _, arg := range args {
		if arg != nil {
			vm.stack[vm.sp] = arg
		} else {
			vm.stack[vm.sp] = _undefined
		}
		vm.sp++
	}
}

func (f *baseJsFuncObject) asyncCall(call FunctionCall, vmCall func(*vm, int)) Value {
	f.prepareForVmCall(call)
	ar := &asyncRunner{
		f:      f.val,
		vmCall: vmCall,
	}
	ar.start(len(call.Arguments))
	return ar.promiseCap.promise
}

func (f *asyncFuncObject) Call(call FunctionCall) Value {
	return f.asyncCall(call, f.baseJsFuncObject.vmCall)
}

func (f *asyncFuncObject) init(name unistring.String, length Value) {
	f.baseJsFuncObject.init(name, length)
	f.callFn = f.Call
}

func (f *asyncArrowFuncObject) Call(call FunctionCall) Value {
	return f.asyncCall(call, f.arrowFuncObject.vmCall)
}

func (f *asyncArrowFuncObject) init(name unistring.String, length Value) {
	f.baseJsFuncObject.init(name, length)
	f.callFn = f.Call
}

func (f *asyncArrowFuncObject) vmCall(vm *vm, n int) {
	f.asyncVmCall(vm, n, f.arrowFuncObject.vmCall)
}

func (f *asyncMethodFuncObject) Call(call FunctionCall) Value {
	return f.asyncCall(call, f.methodFuncObject.vmCall)
}

func (f *asyncMethodFuncObject) init(name unistring.String, length Value) {
	f.baseJsFuncObject.init(name, length)
	f.callFn = f.Call
}

func (f *asyncMethodFuncObject) vmCall(vm *vm, n int) {
	f.asyncVmCall(vm, n, f.methodFuncObject.vmCall)
}

func (f *baseJsFuncObject) asyncVmCall(vm *vm, n int, vmCall func(*vm, int)) {
	ar := &asyncRunner{
		f:      f.val,
		vmCall: vmCall,
	}
	ar.start(n)
	vm.push(ar.promiseCap.promise)
	vm.pc++
}

func (f *asyncFuncObject) vmCall(vm *vm, n int) {
	f.asyncVmCall(vm, n, f.baseJsFuncObject.vmCall)
}

type asyncRunner struct {
	gen        generator
	promiseCap *promiseCapability
	f          *Object
	vmCall     func(*vm, int)
}

func (ar *asyncRunner) onFulfilled(call FunctionCall) Value {
	ar.gen.vm.curAsyncRunner = ar
	defer func() {
		ar.gen.vm.curAsyncRunner = nil
	}()
	arg := call.Argument(0)
	res, resType, ex := ar.gen.next(arg)
	_ = ar.step(res, resType == resultNormal, ex)
	return _undefined
}

func (ar *asyncRunner) onRejected(call FunctionCall) Value {
	ar.gen.vm.curAsyncRunner = ar
	defer func() {
		ar.gen.vm.curAsyncRunner = nil
	}()
	reason := call.Argument(0)
	res, resType, ex := ar.gen.nextThrow(reason)
	_ = ar.step(res, resType == resultNormal, ex)
	return _undefined
}

func (ar *asyncRunner) step(res Value, done bool, ex *Exception) *Exception {
	r := ar.f.runtime
	for {
		if done || ex != nil {
			if ex == nil {
				ar.promiseCap.resolve(res)
			} else {
				ar.promiseCap.reject(ex.val)
			}
			return ex
		}

		// await
		var promise *Object
		ex = r.vm.try(func() {
			promise = r.promiseResolve(r.getPromise(), res)
		})
		if ex != nil {
			// Await() propagates an abrupt completion from PromiseResolve() as a throw at the
			// await expression, so resume the generator with the exception. It may be caught
			// (or run finally blocks) inside the async function.
			var resType resultType
			res, resType, ex = ar.gen.nextThrow(ex.val)
			done = resType == resultNormal
			continue
		}
		promise.self.(*Promise).addReactions(&promiseReaction{
			typ:         promiseReactionFulfill,
			handler:     &jobCallback{callback: ar.onFulfilled},
			asyncRunner: ar,
		}, &promiseReaction{
			typ:         promiseReactionReject,
			handler:     &jobCallback{callback: ar.onRejected},
			asyncRunner: ar,
		})
		return nil
	}
}

func (ar *asyncRunner) start(nArgs int) {
	r := ar.f.runtime
	ar.gen.vm = r.vm
	ar.promiseCap = r.newPromiseCapability(r.getPromise())
	sp := r.vm.sp
	ctx := ar.gen.enter()
	// Deferred so that the frames are also popped if step() is aborted by an uncatchable panic (e.g. an
	// Interrupt). Otherwise the call stack never becomes empty again and the job queue is never drained.
	defer ar.gen.leaveNext(ctx)
	ar.vmCall(r.vm, nArgs)
	res, resType, ex := ar.gen.step()
	ex = ar.step(res, resType == resultNormal, ex)
	if ex != nil {
		r.vm.sp = sp - nArgs - 2
	}
}

type generator struct {
	ctx       execCtx
	vm        *vm
	returning Value

	tryStackLen, iterStackLen, refStackLen uint32
}

func (g *generator) storeLengths() {
	g.tryStackLen, g.iterStackLen, g.refStackLen = uint32(len(g.vm.tryStack)), uint32(len(g.vm.iterStack)), uint32(len(g.vm.refStack))
}

func (g *generator) enter() (ctx genEnterNextCtx) {
	g.vm.pushCtx()
	ctx.callStackLen, ctx.tryStackLen = len(g.vm.callStack), len(g.vm.tryStack)
	g.vm.pushTryFrame(tryPanicMarker, -1)
	g.vm.prg, g.vm.sb, g.vm.pc = nil, -1, -2 // so that vm.run() halts after ret
	g.storeLengths()
	return
}

func (g *generator) enterNextFinallyFrame() (canContinue bool) {
	vm := g.vm
	callStackLen := len(vm.callStack)

	for len(vm.tryStack) > 0 {
		tf := &vm.tryStack[len(vm.tryStack)-1]
		if int(tf.callStackLen) != callStackLen { // have we breached the function boundary?
			break
		}
		ex := vm.restoreStacks(tf.iterLen, tf.refLen)
		if ex != nil {
			vm.throw(ex)
			return true
		}
		if tf.finallyPos >= 0 {
			vm.sp = int(tf.sp)
			vm.stash = tf.stash
			vm.privEnv = tf.privEnv
			vm.pc = int(tf.finallyPos)
			// Use -1 rather than tryPanicMarker so that handleThrow() treats this as a regular
			// frame with no handler: it will pop the frame and continue unwinding through any
			// enclosing finally blocks. If this state ever needs to be distinguished from an
			// ordinary no-handler frame, this should become a dedicated marker instead.
			tf.catchPos = -1
			tf.finallyPos = -1
			tf.finallyRet = -2 // -1 would cause it to continue after leaveFinally
			return true
		}
		vm.popTryFrame()
	}
	return
}

func (g *generator) step() (res Value, resultType resultType, ex *Exception) {
	vm := g.vm
	if g.returning == nil {
		for {
			ex = vm.runTryInner()
			if ex != nil {
				return
			}
			if vm.halted() {
				break
			}
		}
		res = vm.pop()
	} else {
		for {
			ex = vm.runTryInner()
			if ex != nil {
				if vm.prg != nil || vm.pc != -2 {
					// The exception was thrown in the outermost finally block, it never got to leaveFinally
					// which does popTryFrame()
					vm.popTryFrame()
				}
				return
			}

			if !vm.halted() {
				// An exception thrown by a nested call (e.g. a constructor) was caught by
				// handleThrow(), which set pc to a catch/finally handler. runTryInner() returned
				// without executing it, so continue running.
				continue
			}

			if vm.prg != nil && vm.pc == -2 { // normal exit from finally
				if g.enterNextFinallyFrame() {
					continue
				}

				// All finally blocks have exited without result
				res, g.returning = g.returning, nil
				ex = vm.restoreStacks(g.iterStackLen, g.refStackLen)
				if ex != nil {
					return
				}
				vm.sp = vm.sb - 1
				vm.callStack = vm.callStack[:len(vm.callStack)-1]

				return
			}
			res = vm.pop()
			if vm.prg == nil { // It was a return, not a yield
				return
			}
			break
		}
	}

	if ym, ok := res.(*yieldMarker); ok {
		resultType = ym.resultType
		g.ctx = execCtx{}
		vm.pc = -vm.pc + 1
		if res != yieldEmpty {
			res = vm.pop()
		} else {
			res = nil
		}
		vm.suspend(&g.ctx, g.tryStackLen, g.iterStackLen, g.refStackLen)
		vm.sp = vm.sb - 1
		vm.callStack = vm.callStack[:len(vm.callStack)-1] // remove the frame with pc == -2, as ret would do
	}
	return
}

type genEnterNextCtx struct {
	callStackLen, tryStackLen int
}

func (g *generator) enterNext() (ctx genEnterNextCtx) {
	g.vm.pushCtx()
	ctx.callStackLen, ctx.tryStackLen = len(g.vm.callStack), len(g.vm.tryStack)
	g.vm.pushTryFrame(tryPanicMarker, -1)
	g.vm.callStack = append(g.vm.callStack, context{pc: -2}) // extra frame so that vm.run() halts after ret
	g.storeLengths()
	g.vm.resume(&g.ctx)
	return
}

func (g *generator) leaveNext(ctx genEnterNextCtx) {
	g.vm.callStack = g.vm.callStack[:ctx.callStackLen]
	g.vm.tryStack = g.vm.tryStack[:ctx.tryStackLen]
	g.vm.popCtx()
}

func (g *generator) next(v Value) (Value, resultType, *Exception) {
	ctx := g.enterNext()
	defer g.leaveNext(ctx)

	if v != nil {
		g.vm.push(v)
	}
	res, done, ex := g.step()
	return res, done, ex
}

func (g *generator) nextThrow(v interface{}) (Value, resultType, *Exception) {
	ctx := g.enterNext()
	defer g.leaveNext(ctx)

	ex := g.vm.handleThrow(v)
	if ex != nil {
		return nil, resultNormal, ex
	}

	res, resType, ex := g.step()
	return res, resType, ex
}

func (g *generatorObject) init(vmCall func(*vm, int), nArgs int) {
	g.baseObject.init()
	vm := g.val.runtime.vm
	g.gen.vm = vm

	ctx := g.gen.enter()
	defer g.gen.leaveNext(ctx) // see asyncRunner.start()
	vmCall(vm, nArgs)

	_, _, ex := g.gen.step()

	if ex != nil {
		panic(ex)
	}

	g.state = genStateSuspendedStart
}

func (g *generatorObject) validate() {
	if g.state == genStateExecuting {
		panic(g.val.runtime.NewTypeError("Illegal generator state"))
	}
}

func (g *generatorObject) step(res Value, resType resultType, ex *Exception) Value {
	if ex != nil {
		g.delegated = nil
		g.state = genStateCompleted
		panic(ex)
	}
	switch resType {
	case resultYield:
		g.state = genStateSuspendedYield
		return g.val.runtime.createIterResultObject(res, false)
	case resultYieldDelegate:
		g.state = genStateSuspendedYield
		return g.delegate(res)
	case resultYieldRes:
		g.state = genStateSuspendedYieldRes
		return g.val.runtime.createIterResultObject(res, false)
	case resultYieldDelegateRes:
		g.state = genStateSuspendedYieldRes
		return g.delegate(res)
	case resultNormal:
		g.state = genStateCompleted
		return g.val.runtime.createIterResultObject(res, true)
	default:
		panic(g.val.runtime.NewTypeError("Runtime bug: unexpected result type: %v", resType))
	}
}

func (g *generatorObject) stepResult(res Value, resType resultType, ex *Exception) (Value, bool) {
	if ex != nil {
		g.delegated = nil
		g.state = genStateCompleted
		panic(ex)
	}
	switch resType {
	case resultYield:
		g.state = genStateSuspendedYield
		return res, true
	case resultYieldDelegate:
		g.state = genStateSuspendedYield
		return g.delegateResult(res)
	case resultYieldRes:
		g.state = genStateSuspendedYieldRes
		return res, true
	case resultYieldDelegateRes:
		g.state = genStateSuspendedYieldRes
		return g.delegateResult(res)
	case resultNormal:
		g.state = genStateCompleted
		return res, false
	default:
		panic(g.val.runtime.NewTypeError("Runtime bug: unexpected result type: %v", resType))
	}
}

func (g *generatorObject) delegate(v Value) Value {
	ex := g.val.runtime.try(func() {
		g.delegated = g.val.runtime.getIterator(v, nil)
	})
	if ex != nil {
		g.delegated = nil
		g.state = genStateCompleted
		return g.step(g.gen.nextThrow(ex))
	}
	return g.next(_undefined)
}

func (g *generatorObject) delegateResult(v Value) (Value, bool) {
	ex := g.val.runtime.try(func() {
		g.delegated = g.val.runtime.getIterator(v, nil)
	})
	if ex != nil {
		g.delegated = nil
		g.state = genStateCompleted
		return g.stepResult(g.gen.nextThrow(ex))
	}
	return g.nextResult(_undefined)
}

func (g *generatorObject) tryCallDelegated(fn func() (Value, bool)) (ret Value, done bool) {
	ex := g.val.runtime.try(func() {
		ret, done = fn()
	})
	if ex != nil {
		g.delegated = nil
		g.state = genStateExecuting
		return g.step(g.gen.nextThrow(ex)), false
	}
	return
}

func (g *generatorObject) callDelegated(method func(FunctionCall) Value, v Value) (Value, bool) {
	res := g.val.runtime.toObject(method(FunctionCall{This: g.delegated.iterator, Arguments: []Value{nilSafe(v)}}))
	if iteratorComplete(res) {
		g.delegated = nil
		return iteratorValue(res), true
	}
	return res, false
}

func (g *generatorObject) nextResult(v Value) (Value, bool) {
	g.validate()
	if g.state == genStateCompleted {
		return _undefined, false
	}
	if g.delegated != nil {
		var value Value
		var valid bool
		ex := g.val.runtime.try(func() {
			if g.delegated.nextRes != nil {
				value, valid = g.delegated.nextRes(v)
			} else {
				res := g.val.runtime.toObject(g.delegated.next(FunctionCall{This: g.delegated.iterator, Arguments: []Value{nilSafe(v)}}))
				value = iteratorValue(res)
				valid = !iteratorComplete(res)
			}
		})
		if ex != nil {
			g.delegated = nil
			g.state = genStateExecuting
			return g.stepResult(g.gen.nextThrow(ex))
		}

		if valid {
			return value, true
		} else {
			g.delegated = nil
			v = value
		}
	}
	if g.state != genStateSuspendedYieldRes {
		v = nil
	}
	g.state = genStateExecuting
	return g.stepResult(g.gen.next(v))
}

func (g *generatorObject) next(v Value) Value {
	g.validate()
	if g.state == genStateCompleted {
		return g.val.runtime.createIterResultObject(_undefined, true)
	}
	if g.delegated != nil {
		res, done := g.tryCallDelegated(func() (Value, bool) {
			return g.callDelegated(g.delegated.next, v)
		})
		if !done {
			return res
		} else {
			v = res
		}
	}
	if g.state != genStateSuspendedYieldRes {
		v = nil
	}
	g.state = genStateExecuting
	return g.step(g.gen.next(v))
}

func (g *generatorObject) throw(v Value) Value {
	g.validate()
	if g.state == genStateSuspendedStart {
		g.state = genStateCompleted
	}
	if g.state == genStateCompleted {
		panic(v)
	}
	if d := g.delegated; d != nil {
		res, done := g.tryCallDelegated(func() (Value, bool) {
			method := toMethod(g.delegated.iterator.self.getStr("throw", nil))
			if method != nil {
				return g.callDelegated(method, v)
			}
			g.delegated = nil
			d.returnIter()
			panic(g.val.runtime.NewTypeError("The iterator does not provide a 'throw' method"))
		})
		if !done {
			return res
		}
		if g.state != genStateSuspendedYieldRes {
			res = nil
		}
		g.state = genStateExecuting
		return g.step(g.gen.next(res))
	}
	g.state = genStateExecuting
	return g.step(g.gen.nextThrow(v))
}

func (g *generatorObject) _return(v Value) Value {
	g.validate()
	if g.state == genStateSuspendedStart {
		g.state = genStateCompleted
	}

	if g.state == genStateCompleted {
		return g.val.runtime.createIterResultObject(v, true)
	}

	if d := g.delegated; d != nil {
		res, done := g.tryCallDelegated(func() (Value, bool) {
			method := toMethod(g.delegated.iterator.self.getStr("return", nil))
			if method != nil {
				return g.callDelegated(method, v)
			}
			g.delegated = nil
			return v, true
		})
		if !done {
			return res
		} else {
			v = res
		}
	}

	g.gen.returning = v
	g.state = genStateExecuting
	ctx := g.gen.enterNext()
	// Deferred before enterNextFinallyFrame() and restoreStacks(): both may close iterators, i.e. run JS that can
	// be interrupted.
	defer g.gen.leaveNext(ctx)
	canContinue := g.gen.enterNextFinallyFrame()
	if !canContinue {
		vm := g.gen.vm
		g.state = genStateCompleted

		ex := vm.restoreStacks(g.gen.iterStackLen, g.gen.refStackLen)

		if ex != nil {
			panic(ex)
		}

		vm.sp = vm.sb - 1

		return g.val.runtime.createIterResultObject(v, true)
	}
	res, done, ex := g.gen.step()

	return g.step(res, done, ex)
}

func (f *baseJsFuncObject) generatorCall(vmCall func(*vm, int), nArgs int) Value {
	o := &Object{runtime: f.val.runtime}

	genObj := &generatorObject{
		baseObject: baseObject{
			class:      classObject,
			val:        o,
			extensible: true,
		},
	}
	o.self = genObj
	genObj.init(vmCall, nArgs)
	genObj.prototype = o.runtime.getPrototypeFromCtor(f.val, nil, o.runtime.getGeneratorPrototype())
	return o
}

func (f *baseJsFuncObject) generatorVmCall(vmCall func(*vm, int), nArgs int) {
	vm := f.val.runtime.vm
	vm.push(f.generatorCall(vmCall, nArgs))
	vm.pc++
}

func (f *generatorFuncObject) vmCall(_ *vm, nArgs int) {
	f.generatorVmCall(f.baseJsFuncObject.vmCall, nArgs)
}

func (f *generatorFuncObject) Call(call FunctionCall) Value {
	f.prepareForVmCall(call)
	return f.generatorCall(f.baseJsFuncObject.vmCall, len(call.Arguments))
}

func (f *generatorFuncObject) init(name unistring.String, length Value) {
	f.baseJsFuncObject.init(name, length)
	f.callFn = f.Call
}

func (f *generatorFuncObject) assertConstructor() func(args []Value, newTarget *Object) *Object {
	return nil
}

func (f *generatorMethodFuncObject) vmCall(_ *vm, nArgs int) {
	f.generatorVmCall(f.methodFuncObject.vmCall, nArgs)
}

func (f *generatorMethodFuncObject) Call(call FunctionCall) Value {
	f.prepareForVmCall(call)
	return f.generatorCall(f.methodFuncObject.vmCall, len(call.Arguments))
}

func (f *generatorMethodFuncObject) init(name unistring.String, length Value) {
	f.baseJsFuncObject.init(name, length)
	f.callFn = f.Call
}
