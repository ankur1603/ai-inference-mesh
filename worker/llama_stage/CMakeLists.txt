cmake_minimum_required(VERSION 3.18)
project(mesh_llama_stage LANGUAGES CXX)

set(MESH_LLAMA_SOURCE "" CACHE PATH "Pinned source tree for a self-contained build")
set(MESH_STAGE_OUTPUT "" CACHE PATH "Output directory for the stage library")
option(MESH_PORTABLE_STAGE "Build for the architecture baseline rather than the build machine" OFF)

if(MESH_PORTABLE_STAGE AND MSVC)
  set(CMAKE_MSVC_RUNTIME_LIBRARY "MultiThreaded$<$<CONFIG:Debug>:Debug>")
endif()

if(MESH_LLAMA_SOURCE)
  set(CMAKE_POSITION_INDEPENDENT_CODE ON)
  set(BUILD_SHARED_LIBS OFF CACHE BOOL "" FORCE)
  set(LLAMA_BUILD_TESTS OFF CACHE BOOL "" FORCE)
  set(LLAMA_BUILD_TOOLS OFF CACHE BOOL "" FORCE)
  set(LLAMA_BUILD_EXAMPLES OFF CACHE BOOL "" FORCE)
  set(LLAMA_BUILD_SERVER OFF CACHE BOOL "" FORCE)
  set(LLAMA_BUILD_APP OFF CACHE BOOL "" FORCE)
  set(GGML_METAL OFF CACHE BOOL "" FORCE)
  # The source installer previously optimized Windows builds for the local machine.
  if(MESH_PORTABLE_STAGE)
    set(GGML_NATIVE OFF CACHE BOOL "" FORCE)
    if(MSVC)
      # Keep the portable DLL independent of the Visual C++ OpenMP runtime.
      set(GGML_OPENMP OFF CACHE BOOL "" FORCE)
    endif()
    foreach(feature AVX AVX2 BMI2 F16C FMA)
      set(GGML_${feature} OFF CACHE BOOL "" FORCE)
    endforeach()
  else()
    set(GGML_NATIVE "${WIN32}" CACHE BOOL "" FORCE)
  endif()
  set(GGML_BACKEND_DL OFF CACHE BOOL "" FORCE)
  add_subdirectory("${MESH_LLAMA_SOURCE}" llama)
  set(MESH_GGML_LIBRARIES ggml ggml-base)
else()
  find_package(llama CONFIG REQUIRED)
  find_package(ggml CONFIG REQUIRED)
  set(MESH_GGML_LIBRARIES ggml::ggml ggml::ggml-base)
endif()

add_library(mesh_llama_stage SHARED native.cpp)
target_compile_features(mesh_llama_stage PRIVATE cxx_std_17)
target_link_libraries(mesh_llama_stage PRIVATE llama ${MESH_GGML_LIBRARIES})
set_target_properties(mesh_llama_stage PROPERTIES WINDOWS_EXPORT_ALL_SYMBOLS ON)
if(MESH_STAGE_OUTPUT)
  set_target_properties(mesh_llama_stage PROPERTIES
    LIBRARY_OUTPUT_DIRECTORY "${MESH_STAGE_OUTPUT}"
    RUNTIME_OUTPUT_DIRECTORY "${MESH_STAGE_OUTPUT}"
    LIBRARY_OUTPUT_DIRECTORY_RELEASE "${MESH_STAGE_OUTPUT}"
    RUNTIME_OUTPUT_DIRECTORY_RELEASE "${MESH_STAGE_OUTPUT}")
endif()
